package engine

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/knoxxr/bangdb/internal/btree"
	"github.com/knoxxr/bangdb/internal/pager"
	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/store"
	"github.com/knoxxr/bangdb/internal/value"
)

// execCtx carries what a single statement needs to run.
type execCtx struct {
	v     *pager.View
	tv    *pager.View // of the session's TEMP database, or nil
	cat   *Catalog
	tx    *Tx // nil for read-only execution
	args  []any
	ctx   context.Context
	ticks uint32
	outer *outerCtx // set when planning a subquery

	ctes      *cteScope   // the WITH tables visible to what is being planned
	curSelect *sql.Select // the SELECT being planned

	fkDepth int          // nesting of views and WITH tables
	spill   *spillConfig // nil: defaults

	// keepJoinOrder disables join reordering while a SELECT whose ORDER BY
	// and LIMIT may use the first table's order is planned.
	keepJoinOrder bool

	pushed bool // running a copy of a query with pushed filters

	keyPart []byte // key part of the index entry being visited (covering scans)

	triggerDepth int     // nesting of trigger bodies
	firing       *firing // the triggers whose bodies are running
	or           string  // conflict handling of the statement that fired the trigger
	actionDepth  int     // nesting of foreign key actions

	changing     bool                   // INSERT, UPDATE or DELETE got as far as visiting rows
	closureWrite bool                   // closure maintenance: may write closure tables
	graphs       map[string]*graphEdges // edge sets read by graph_walk/graph_path in this statement

	lastTable *Table // cache of rows()
	lastRoot  uint32
	lastRows  store.TableStore
	plans     *planCache // nil: no plan reuse

	funcs   *funcRegistry            // the application's functions
	session *session                 // for last_insert_rowid() and changes()
	clock   *time.Time               // the time of the statement, once asked for
	shared  map[*sql.Select]*subplan // subqueries used as row values
}

// tick is called once per row visited; every 256 rows it checks whether the
// statement was canceled or timed out.
func (x *execCtx) tick() error {
	x.ticks++
	if x.ticks&255 == 0 && x.ctx != nil {
		if err := x.ctx.Err(); err != nil {
			return interrupted(err)
		}
	}
	return nil
}

func (x *execCtx) exec(s sql.Stmt) (Result, error) {
	switch st := s.(type) {
	case *sql.Select:
		return x.execSelect(st)
	case *sql.Pragma:
		if st.Value == nil || st.Call {
			return x.pragma(st)
		}
	case *sql.Explain:
		if st.Analyze {
			return x.explainAnalyze(st.Stmt)
		}
		return x.explain(st.Stmt)
	}
	if x.tx == nil {
		return Result{}, errors.New("bangdb: write statement outside of a write transaction")
	}
	if err := x.closureGuard(s); err != nil {
		return Result{}, err
	}
	switch s.(type) {
	case *sql.DropIndex, *sql.DropTable: // may be what gets rid of the index
	default:
		if err := x.refreshIndexes(); err != nil {
			return Result{}, err
		}
	}
	switch st := s.(type) {
	case *sql.Insert:
		defer x.pushCTEs(st.With)()
		return x.afterDML(x.execInsert(st))
	case *sql.Update:
		defer x.pushCTEs(st.With)()
		return x.afterDML(x.execUpdate(st))
	case *sql.Delete:
		defer x.pushCTEs(st.With)()
		return x.afterDML(x.execDelete(st))
	case *sql.CreateTable:
		return Result{}, x.createTable(st)
	case *sql.DropTable:
		return Result{}, x.dropTable(st)
	case *sql.CreateIndex:
		return Result{}, x.createIndex(st)
	case *sql.DropIndex:
		return Result{}, x.dropIndex(st)
	case *sql.AlterTableAddColumn:
		return Result{}, x.addColumn(st)
	case *sql.AlterTableRename:
		t := x.cat.findTable(st.Schema, st.Table)
		if err := x.renameTable(st); err != nil {
			return Result{}, err
		}
		return Result{}, x.closureRenamed(st, t)
	case *sql.AlterTableRenameColumn:
		t := x.cat.findTable(st.Schema, st.Table)
		if err := x.renameColumn(st); err != nil {
			return Result{}, err
		}
		return Result{}, x.closureRenamed(st, t)
	case *sql.AlterTableDropColumn:
		return Result{}, x.dropColumn(st)
	case *sql.AlterTableAlterColumn:
		return Result{}, x.alterColumn(st)
	case *sql.CreateView:
		return Result{}, x.createView(st)
	case *sql.DropView:
		return Result{}, x.dropView(st)
	case *sql.CreateTrigger:
		return Result{}, x.createTrigger(st)
	case *sql.DropTrigger:
		return Result{}, x.dropTrigger(st)
	case *sql.CreateClosure:
		return Result{}, x.createClosure(st)
	case *sql.DropClosure:
		return Result{}, x.dropClosure(st)
	case *sql.Analyze:
		return Result{}, x.analyze(st)
	case *sql.Reindex:
		return Result{}, x.reindex(st)
	case *sql.Pragma:
		return x.pragma(st)
	}
	return Result{}, fmt.Errorf("bangdb: unsupported statement %T", s)
}

// afterDML finishes an INSERT, UPDATE or DELETE: when it is a statement of
// its own (not a trigger body), the closures over the tables it changed are
// brought up to date.
func (x *execCtx) afterDML(res Result, err error) (Result, error) {
	kept := err == nil || haltAction(err) == "FAIL" // the changes stay
	if x.triggerDepth == 0 && (!x.closureWrite || len(x.tx.fkNow) > 0) {
		checks := x.tx.fkNow
		x.tx.fkNow = nil
		if kept {
			if e := x.verifyForeignKeys(checks); e != nil {
				err, kept = e, false
			}
		}
		if kept && !x.closureWrite {
			if e := x.flushClosures(); e != nil {
				err, kept = e, false
			}
		}
		if !kept {
			x.tx.closureDirty = nil // the statement is rolled back
		}
	}
	if !kept {
		res = Result{}
	}
	if x.session != nil && (kept || x.changing) { // else it did not compile
		x.session.changes.Store(res.RowsAffected)
	}
	if err != nil {
		return Result{}, err
	}
	return res, nil
}

// table finds the table that a statement changes.
func (x *execCtx) table(sch, name string) (*Table, error) {
	t := x.cat.findTable(sch, name)
	if t == nil {
		if x.cat.findView(sch, name) != nil {
			return nil, fmt.Errorf("bangdb: cannot modify %s because it is a view", name)
		}
		return nil, fmt.Errorf("bangdb: no such table: %s", name)
	}
	return t, nil
}

// constraintError matches ErrConstraint with errors.Is.
type constraintError struct {
	msg string
	or  string // the ON CONFLICT clause of the constraint
}

func (e *constraintError) Error() string        { return "bangdb: " + e.msg }
func (e *constraintError) Is(target error) bool { return target == ErrConstraint }

func constraintErr(format string, args ...any) error {
	return &constraintError{msg: fmt.Sprintf(format, args...)}
}

// haltError is an error that does not just undo its statement: after FAIL
// the rows changed before it stay changed, ROLLBACK undoes the transaction.
type haltError struct {
	action string // FAIL or ROLLBACK
	err    error
}

func (e *haltError) Error() string { return e.err.Error() }
func (e *haltError) Unwrap() error { return e.err }

func halt(action string, err error) error {
	if action == "FAIL" || action == "ROLLBACK" {
		return &haltError{action, err}
	}
	return err
}

// haltAction returns what err does: FAIL, ROLLBACK or "" (ABORT).
func haltAction(err error) string {
	var h *haltError
	if errors.As(err, &h) {
		return h.action
	}
	return ""
}

// violated decides about a row that failed with err: skip it or fail. or is
// the conflict handling of the statement, which goes before that of the
// constraint. Errors other than violated constraints always fail.
func violated(err error, or string) (skip bool, _ error) {
	if !ignorable(err) {
		return false, err
	}
	if or == "" {
		var c *constraintError
		errors.As(err, &c)
		or = c.or
	}
	if or == "IGNORE" {
		return true, nil
	}
	return false, halt(or, err)
}

func (ix *Index) violated(t *Table) error {
	return &constraintError{fmt.Sprintf("UNIQUE constraint failed: %s.%s", t.Name, strings.Join(ix.Columns, ", "+t.Name+".")), ix.Or}
}

func (t *Table) rowidViolated() error {
	name := "rowid"
	if t.RowidCol >= 0 {
		name = t.Columns[t.RowidCol].Name
	}
	return &constraintError{fmt.Sprintf("UNIQUE constraint failed: %s.%s", t.Name, name), t.RowidOr}
}

// ---- row storage helpers ----
//
// Rows and index entries are reached only through package store, so tables
// can use other storage kinds than the B+tree.

// defaultStore is the storage kind of tables created without USING.
var defaultStore = ""

// SetDefaultStore sets the storage kind of tables created without USING
// ("" or "btree" = the B+tree row store). It is meant for tests that run a
// whole suite against another kind; it is not safe to call concurrently
// with CREATE TABLE.
func SetDefaultStore(name string) { defaultStore = name }

// rows returns the store holding t's rows in the statement's view. The
// last one is kept, as row fetches by rowid come in long runs.
func (x *execCtx) rows(t *Table) store.TableStore {
	if x.lastTable != t || x.lastRoot != t.Root {
		var s store.TableStore
		if t.storeCfg != nil {
			s = t.kind.(store.ConfigurableKind).OpenConfigured(x.pages(t.temp), t.Root, t.storeCfg)
		} else {
			s = t.kind.Open(x.pages(t.temp), t.Root)
		}
		x.lastTable, x.lastRoot, x.lastRows = t, t.Root, s
	}
	return x.lastRows
}

// index returns the store holding ix's entries.
func (x *execCtx) index(ix *Index) store.IndexStore {
	return ix.kind.OpenIndex(x.pages(ix.temp), ix.Root)
}

// timeColumn returns the column whose order is t's rowid order (a
// time-series table's time column), or -1.
func (t *Table) timeColumn() int {
	if t.storeCfg == nil {
		return -1
	}
	return t.timeCol
}

// padRow completes a stored row: rows written before ALTER TABLE ADD COLUMN
// are shorter.
func padRow(t *Table, row []any) []any {
	for len(row) < len(t.Columns) {
		row = append(row, t.Columns[len(row)].defConst)
	}
	return row
}

func (x *execCtx) decodeRow(t *Table, data []byte) ([]any, error) {
	row, err := value.DecodeRow(data)
	if err != nil {
		return nil, err
	}
	return padRow(t, row), nil
}

func (x *execCtx) getRow(t *Table, rowid int64) ([]any, bool, error) {
	row, ok, err := x.rows(t).Get(rowid)
	if err != nil || !ok {
		return nil, false, err
	}
	return padRow(t, row), true, nil
}

// scanRows visits t's rows with lo <= rowid <= hi in rowid order (desc:
// descending), checking for cancellation.
func (x *execCtx) scanRows(t *Table, lo, hi int64, desc bool, fn func(rowid int64, row []any) (bool, error)) error {
	return x.rows(t).Scan(lo, hi, desc, func(rowid int64, row []any) (bool, error) {
		if err := x.tick(); err != nil {
			return false, err
		}
		return fn(rowid, padRow(t, row))
	})
}

// scanAll visits every row of t in rowid order.
func (x *execCtx) scanAll(t *Table, fn func(rowid int64, row []any) (bool, error)) error {
	return x.scanRows(t, store.MinRowid, store.MaxRowid, false, fn)
}

// indexEntry returns the entry of row in ix, or nil when ix is partial and
// does not cover the row.
func indexEntry(ix *Index, row []any, rowid int64) ([]byte, error) {
	if ok, err := ix.covers(row); !ok || err != nil {
		return nil, err
	}
	if err := ix.checkExprs(row); err != nil {
		return nil, err
	}
	return append(ix.key(row), value.EncodeRowID(rowid)...), nil
}

// covers reports whether a partial index has an entry for row (a NULL
// condition counts as false); a full index covers every row.
func (ix *Index) covers(row []any) (bool, error) {
	if ix.pred == nil {
		return true, nil
	}
	r := make([]any, len(ix.defs)+1) // hidden rowid unknown
	copy(r[len(row):], ix.defs[min(len(row), len(ix.defs)):])
	copy(r, row)
	v, err := ix.pred(&env{row: r})
	if err != nil || v == nil {
		return false, err
	}
	ok, _ := value.Truthy(v)
	return ok, nil
}

// findKey returns a row other than self whose values in ix equal those of
// row (row must have every index column set).
func (x *execCtx) findKey(t *Table, ix *Index, row []any, self int64) (int64, bool, error) {
	full := ix.fullKey(row)
	prefix, trunc := truncKey(full)
	c := x.index(ix).Seek(prefix)
	for ; c.Valid() && bytes.HasPrefix(c.Key(), prefix); c.Next() {
		id := value.DecodeRowID(c.Key()[len(c.Key())-8:])
		if id == self {
			continue
		}
		if trunc {
			other, ok, err := x.getRow(t, id)
			if err != nil {
				return 0, false, err
			}
			if !ok || !bytes.Equal(ix.fullKey(other), full) {
				continue // shares only the truncated prefix
			}
		}
		return id, true, nil
	}
	return 0, false, c.Err()
}

// checkUnique fails if another row (not self) has the same values in ix.
func (x *execCtx) checkUnique(t *Table, ix *Index, row []any, self int64) error {
	if !ix.Unique || ix.hasNull(row) {
		return nil
	}
	if ok, err := ix.covers(row); !ok || err != nil {
		return err
	}
	if _, found, err := x.findKey(t, ix, row, self); err != nil || !found {
		return err
	}
	return ix.violated(t)
}

// nextRowid returns the id for the next row of t, as SQLite chooses it: one
// more than the largest id in the table, or with AUTOINCREMENT than any id
// the table ever gave.
func (x *execCtx) nextRowid(t *Table) (int64, error) {
	key := t.key()
	if id, ok := x.tx.rowids[key]; ok {
		return id, nil
	}
	last, ok, err := x.rows(t).Last()
	if err != nil {
		return 0, err
	}
	high := int64(0)
	if ok {
		high = last
	}
	if t.autoIncrement() {
		high = max(high, 0)
		// AUTOINCREMENT never reuses ids, even after the largest row was
		// deleted: honour the recorded high-water mark.
		if hw, err := x.sequence(t); err != nil {
			return 0, err
		} else if hw > high {
			high = hw
		}
	}
	if high == math.MaxInt64 {
		return 0, errors.New("bangdb: rowid space exhausted")
	}
	next := high + 1
	x.tx.rowids[key] = next
	return next, nil
}

// newRowid chooses the id of a row to insert, puts it into row and reports
// whether it is a free one. The table store may choose it later instead
// (store.RowidAssigner). A row that is not inserted after all uses up its id
// only with AUTOINCREMENT.
func (x *execCtx) newRowid(t *Table, row []any) (id int64, free bool, err error) {
	if _, ok := x.rows(t).(store.RowidAssigner); ok {
		return noRow, true, nil
	}
	if t.RowidCol >= 0 && row[t.RowidCol] != nil {
		id = row[t.RowidCol].(int64)
		if t.autoIncrement() {
			if _, err := x.nextRowid(t); err != nil && id != math.MaxInt64 {
				return 0, false, err
			}
			x.noteRowid(t, id)
		}
		return id, false, nil
	}
	if id, err = x.nextRowid(t); err != nil {
		return 0, false, err
	}
	if t.RowidCol >= 0 {
		row[t.RowidCol] = id
		if t.autoIncrement() {
			x.noteRowid(t, id)
		}
		if t.hasGen { // generated columns may use the new id
			if err := prepareRow(t, row); err != nil {
				return 0, false, err
			}
		}
	}
	return id, true, nil
}

// recordRowids stores the ids that rows of an AUTOINCREMENT table used up.
func (x *execCtx) recordRowids(t *Table) error {
	if next, ok := x.tx.rowids[t.key()]; ok && t.autoIncrement() {
		return x.recordSequence(t, next-1)
	}
	return nil
}

// metaSequenceRoot is the header meta slot of the AUTOINCREMENT high-water
// mark tree (table name -> largest rowid ever issued).
const metaSequenceRoot = 1

func (t *Table) autoIncrement() bool {
	return t.RowidCol >= 0 && t.Columns[t.RowidCol].AutoIncrement
}

func (x *execCtx) sequence(t *Table) (int64, error) {
	root := x.pages(t.temp).Meta(metaSequenceRoot)
	if root == 0 {
		return 0, nil
	}
	b, ok, err := btree.Open(x.pages(t.temp), root).Get([]byte(strings.ToLower(t.Name)))
	if err != nil || !ok {
		return 0, err
	}
	return value.DecodeRowID(b), nil
}

// recordSequence raises the AUTOINCREMENT high-water mark of t to id.
func (x *execCtx) recordSequence(t *Table, id int64) error {
	if !t.autoIncrement() {
		return nil
	}
	if hw, err := x.sequence(t); err != nil || hw >= id {
		return err
	}
	root := x.pages(t.temp).Meta(metaSequenceRoot)
	if root == 0 {
		var err error
		if root, err = btree.Create(x.pages(t.temp)); err != nil {
			return err
		}
		x.pages(t.temp).SetMeta(metaSequenceRoot, root)
	}
	return btree.Open(x.pages(t.temp), root).Put([]byte(strings.ToLower(t.Name)), value.EncodeRowID(id))
}

func (x *execCtx) dropSequence(t *Table) error {
	root := x.pages(t.temp).Meta(metaSequenceRoot)
	if root == 0 {
		return nil
	}
	_, err := btree.Open(x.pages(t.temp), root).Delete([]byte(strings.ToLower(t.Name)))
	return err
}

// noteRowid is called for a row that now has this id.
func (x *execCtx) noteRowid(t *Table, id int64) {
	key := t.key()
	if next, ok := x.tx.rowids[key]; ok && id >= next && id < math.MaxInt64 {
		x.tx.rowids[key] = id + 1
	}
}

// freeRowid is called when no row has this id any more.
func (x *execCtx) freeRowid(t *Table, id int64) {
	key := t.key()
	if next, ok := x.tx.rowids[key]; ok && id == next-1 && !t.autoIncrement() {
		delete(x.tx.rowids, key)
	}
}

// prepareRow coerces values to column types and checks NOT NULL and CHECK
// constraints.
func prepareRow(t *Table, row []any) error {
	if err := coerceRow(t, row); err != nil {
		return err
	}
	for i, c := range t.Columns {
		if row[i] == nil && (c.NotNull || (c.PrimaryKey && i != t.RowidCol)) {
			return &constraintError{fmt.Sprintf("NOT NULL constraint failed: %s.%s", t.Name, c.Name), c.NotNullOr}
		}
	}
	return checkRow(t, row)
}

// coerceRow converts the values to the column types and computes the
// generated columns.
func coerceRow(t *Table, row []any) error {
	// Generated columns are computed from the coerced values of the others.
	for pass := 0; pass < 2; pass++ {
		gen := pass == 1
		if gen {
			if !t.hasGen {
				break
			}
			if err := t.generate(row); err != nil {
				return err
			}
		}
		for i, c := range t.Columns {
			if (c.Generated != "") != gen {
				continue
			}
			v, err := value.Coerce(row[i], c.Type)
			if err != nil {
				return fmt.Errorf("bangdb: column %s.%s: %w", t.Name, c.Name, err)
			}
			row[i] = v
		}
	}
	return nil
}

// insertRow writes a new row (already prepared), whose id and free are the
// result of newRowid, and returns its rowid.
func (x *execCtx) insertRow(t *Table, row []any, rowid int64, free bool) (int64, error) {
	rows := x.rows(t)
	if a, ok := rows.(store.RowidAssigner); ok {
		var err error
		if rowid, err = a.AssignRowid(row); err != nil {
			return 0, err
		}
	} else {
		if !free {
			_, exists, err := rows.Get(rowid)
			if err != nil {
				return 0, err
			}
			if exists {
				return 0, t.rowidViolated()
			}
		}
		x.noteRowid(t, rowid)
	}
	for _, ix := range t.uniques {
		if err := x.checkUnique(t, ix, row, rowid); err != nil {
			return 0, err
		}
	}
	if err := x.checkParents(t, rowid, row, nil); err != nil {
		return 0, err
	}
	for _, ix := range t.indexes {
		k, err := indexEntry(ix, row, rowid)
		if err != nil {
			return 0, err
		}
		if k == nil {
			continue
		}
		if err := x.index(ix).Put(k); err != nil {
			return 0, err
		}
	}
	if err := rows.Put(rowid, row); err != nil {
		return 0, err
	}
	x.closureChanged(t, row)
	return rowid, x.v.SpillPoint()
}

func (x *execCtx) deleteRow(t *Table, rowid int64, row []any) error {
	for _, ix := range t.indexes {
		k, err := indexEntry(ix, row, rowid)
		if err != nil {
			return err
		}
		if k == nil {
			continue
		}
		if _, err := x.index(ix).Delete(k); err != nil {
			return err
		}
	}
	if _, err := x.rows(t).Delete(rowid); err != nil {
		return err
	}
	x.freeRowid(t, rowid)
	return x.v.SpillPoint()
}

// ---- DDL ----

func (x *execCtx) createTable(st *sql.CreateTable) error {
	temp, err := isTemp(st.Temp, st.Schema)
	if err != nil {
		return err
	}
	in := x.cat.part(temp)
	if in.table(st.Name) != nil {
		if st.IfNotExists {
			return nil
		}
		return fmt.Errorf("bangdb: table %s already exists", st.Name)
	}
	if in.view(st.Name) != nil {
		return fmt.Errorf("bangdb: there is already a view named %s", st.Name)
	}
	if err := reservedName(st.Name); err != nil {
		return err
	}
	if st.As != nil {
		return x.createTableAs(st)
	}
	t := &Table{Name: st.Name, RowidCol: -1, temp: temp}
	var pkCols []int
	for _, cd := range st.Columns {
		if t.ColIndex(cd.Name) >= 0 {
			return fmt.Errorf("bangdb: duplicate column name: %s", cd.Name)
		}
		col, err := columnFromDef(cd)
		if err != nil {
			return err
		}
		if col.PrimaryKey {
			pkCols = append(pkCols, len(t.Columns))
		}
		t.Columns = append(t.Columns, col)
	}
	if len(t.Columns) == 0 {
		return fmt.Errorf("bangdb: table %s must have at least one column", st.Name)
	}
	for i, cd := range st.Columns {
		if err := t.setGenerated(i, cd.Generated); err != nil {
			return err
		}
	}
	if _, err := t.generatedOrder(); err != nil {
		return err
	}
	if len(t.storedColumns()) == 0 {
		return fmt.Errorf("bangdb: table %s must have a column that is not generated", st.Name)
	}
	resolve := func(names []string) ([]int, []string, error) {
		var idx []int
		var canon []string
		for _, n := range names {
			i := t.ColIndex(n)
			if i < 0 {
				return nil, nil, fmt.Errorf("bangdb: no such column %s in table %s", n, st.Name)
			}
			for _, j := range idx {
				if j == i {
					return nil, nil, fmt.Errorf("bangdb: column %s listed twice", n)
				}
			}
			idx = append(idx, i)
			canon = append(canon, t.Columns[i].Name)
		}
		return idx, canon, nil
	}
	if st.PrimaryKey != nil {
		if len(pkCols) > 0 {
			return fmt.Errorf("bangdb: table %s has more than one primary key", st.Name)
		}
		var err error
		if pkCols, _, err = resolve(st.PrimaryKey); err != nil {
			return err
		}
		for _, i := range pkCols {
			t.Columns[i].PrimaryKey = true
		}
	}
	if len(pkCols) > 1 && len(st.PrimaryKey) == 0 {
		return fmt.Errorf("bangdb: table %s has more than one primary key", st.Name)
	}
	for _, i := range pkCols {
		if t.Columns[i].AutoIncrement && len(pkCols) > 1 {
			return fmt.Errorf("bangdb: AUTOINCREMENT is only allowed on an INTEGER PRIMARY KEY")
		}
	}
	if len(pkCols) == 1 {
		c := t.Columns[pkCols[0]]
		if c.Type == value.Integer && strings.Contains(c.DeclType, "INT") {
			t.RowidCol = pkCols[0]
		} else if c.AutoIncrement {
			return fmt.Errorf("bangdb: AUTOINCREMENT is only allowed on an INTEGER PRIMARY KEY")
		}
	}
	if len(pkCols) > 1 {
		for _, i := range pkCols {
			t.PrimaryKey = append(t.PrimaryKey, t.Columns[i].Name)
		}
	}
	// The keys and their ON CONFLICT clauses.
	var keys [][]string
	addKey := func(cols ...string) {
		if !slices.ContainsFunc(keys, func(k []string) bool { return sameNames(k, cols) }) {
			keys = append(keys, cols)
		}
	}
	for i, c := range t.Columns {
		if i != t.RowidCol && (c.Unique || st.Columns[i].PrimaryKey) {
			addKey(c.Name)
		}
	}
	for i := 0; i <= len(st.Uniques); i++ {
		if st.PrimaryKey != nil && st.PrimaryKeyAt == i && t.RowidCol < 0 {
			addKey(t.primaryKey()...)
		}
		if i < len(st.Uniques) {
			_, canon, err := resolve(st.Uniques[i])
			if err != nil {
				return err
			}
			addKey(canon...)
		}
	}
	ors := make([]string, len(keys))
	conflict := func(cols []string, or string) error {
		k := slices.IndexFunc(keys, func(k []string) bool { return sameNames(k, cols) })
		if k < 0 { // the rowid
			return nil
		}
		if or != "" && ors[k] != "" && or != ors[k] {
			return errors.New("bangdb: conflicting ON CONFLICT clauses specified")
		}
		ors[k] = cmp.Or(ors[k], or)
		return nil
	}
	pkOr := st.PrimaryKeyOr
	for _, cd := range st.Columns {
		if err := conflict([]string{cd.Name}, cd.UniqueOr); err != nil {
			return err
		}
		pkOr = cmp.Or(pkOr, cd.PrimaryKeyOr)
	}
	if t.RowidCol >= 0 {
		t.RowidOr = storedConflict(pkOr)
	} else if err := conflict(t.primaryKey(), pkOr); err != nil {
		return err
	}
	for i, u := range st.Uniques {
		_, canon, _ := resolve(u)
		if err := conflict(canon, st.UniquesOr[i]); err != nil {
			return err
		}
	}
	checks := append([]sql.Expr(nil), st.Checks...)
	for _, cd := range st.Columns {
		if cd.Check != nil {
			checks = append(checks, cd.Check)
		}
	}
	for _, e := range checks {
		if err := t.addCheck(e); err != nil {
			return err
		}
	}

	t.Store = st.Using
	if t.Store == "" {
		t.Store = defaultStore
	}
	if t.Store == "btree" {
		t.Store = "" // the default kind's catalog name
	}
	kind, err := store.Lookup(t.Store)
	if err != nil {
		return err
	}
	t.kind = kind
	t.StoreOptions = st.UsingOptions
	if err := t.configure(); err != nil {
		return err
	}
	x.mutableCatalog(temp)
	in = x.cat.part(temp)
	root, err := kind.Create(x.pages(temp))
	if err != nil {
		return err
	}
	t.Root = root
	in.tables[strings.ToLower(t.Name)] = t
	if err := x.save(temp, tableKey(t.Name), t); err != nil {
		return err
	}
	for i, cols := range keys {
		if err := x.addAutoIndex(t, cols, ors[i]); err != nil {
			return err
		}
	}
	in.link()
	fks := append([]sql.ForeignKey(nil), st.ForeignKeys...)
	for _, cd := range st.Columns {
		if cd.References != nil {
			fk := *cd.References
			fk.Columns = []string{cd.Name}
			fks = append(fks, fk)
		}
	}
	if len(fks) > 0 {
		if err := x.buildForeignKeys(t, fks); err != nil {
			return err
		}
		if err := x.save(temp, tableKey(t.Name), t); err != nil {
			return err
		}
		in.link()
	}
	return x.resolveChildren(t)
}

// reservedName refuses names kept for the database itself.
func reservedName(name string) error {
	for _, prefix := range []string{"bangdb_", "sqlite_", "pragma_"} {
		if strings.HasPrefix(strings.ToLower(name), prefix) {
			return fmt.Errorf("bangdb: names starting with %s are reserved: %s", prefix, name)
		}
	}
	return nil
}

// storedConflict is an ON CONFLICT clause as the catalog has it: ABORT is
// the default.
func storedConflict(or string) string {
	if or == "ABORT" {
		return ""
	}
	return or
}

// addAutoIndex creates the index of a UNIQUE or PRIMARY KEY constraint with
// an ON CONFLICT clause.
func (x *execCtx) addAutoIndex(t *Table, cols []string, or string) error {
	return x.addIndex(&Index{Name: x.cat.part(t.temp).autoIndexName(t, cols), temp: t.temp, Table: t.Name, Columns: cols, Unique: true, Auto: true, Or: storedConflict(or)})
}

// autoIndexName returns a free name for the index of a key of t.
func (c *schema) autoIndexName(t *Table, cols []string) string {
	base := fmt.Sprintf("bangdb_autoindex_%s_%s", t.Name, strings.Join(cols, "_"))
	if sameNames(cols, t.primaryKey()) {
		base = fmt.Sprintf("bangdb_autoindex_%s_pk", t.Name)
	}
	name := base
	for n := 2; c.index(name) != nil; n++ { // UNIQUE (a, b) and UNIQUE (a_b)
		name = fmt.Sprintf("%s_%d", base, n)
	}
	return name
}

// keys returns the keys in the definition of t that need an index: those of
// the primary key and of the UNIQUE columns. The keys of UNIQUE constraints
// of the table are known from their indexes only.
func (t *Table) keys() [][]string {
	var out [][]string
	if t.RowidCol < 0 {
		if pk := t.primaryKey(); pk != nil {
			out = append(out, pk)
		}
	}
	for i, c := range t.Columns {
		if c.Unique && i != t.RowidCol && !(len(out) == 1 && sameNames(out[0], []string{c.Name})) {
			out = append(out, []string{c.Name})
		}
	}
	return out
}

// lostKeys returns the keys without an index. Older versions ignored a key if
// the name for its index was in use.
func (t *Table) lostKeys() [][]string {
	var out [][]string
	for _, k := range t.keys() {
		if !slices.ContainsFunc(t.indexes, func(ix *Index) bool { return ix.Auto && sameNames(ix.Columns, k) }) {
			out = append(out, k)
		}
	}
	return out
}

func sameNames(a, b []string) bool { return slices.EqualFunc(a, b, strings.EqualFold) }

// addCheck adds a CHECK constraint to the definition of t.
func (t *Table) addCheck(e sql.Expr) error {
	if err := validateCheck(e); err != nil {
		return fmt.Errorf("bangdb: %w", err)
	}
	src := sql.FormatExpr(e)
	if _, err := compileCheck(t, src); err != nil {
		return fmt.Errorf("bangdb: CHECK constraint: %w", err)
	}
	t.Checks = append(t.Checks, src)
	return nil
}

// createTableAs runs CREATE TABLE ... AS SELECT: the table gets the columns
// of the query, without constraints, and its rows.
func (x *execCtx) createTableAs(st *sql.CreateTable) error {
	res, err := x.execSelect(st.As)
	if err != nil {
		return err
	}
	def := &sql.CreateTable{Name: st.Name, Schema: st.Schema, Temp: st.Temp, Using: st.Using, UsingOptions: st.UsingOptions}
	used := map[string]bool{}
	for i, name := range res.Columns {
		base := name
		for n := 1; used[strings.ToLower(name)]; n++ {
			name = fmt.Sprintf("%s:%d", base, n)
		}
		used[strings.ToLower(name)] = true
		typ := ""
		if t := res.outTypes[i]; t != value.Any && t != value.Unknown {
			typ = string(t)
		}
		def.Columns = append(def.Columns, sql.ColumnDef{Name: name, Type: typ})
	}
	if err := x.createTable(def); err != nil {
		return err
	}
	temp, _ := isTemp(st.Temp, st.Schema)
	t := x.cat.part(temp).table(st.Name)
	for _, row := range res.Rows {
		if err := prepareRow(t, row); err != nil {
			return err
		}
		id, free, err := x.newRowid(t, row)
		if err != nil {
			return err
		}
		if _, err := x.insertRow(t, row, id, free); err != nil {
			return err
		}
	}
	return nil
}

func columnFromDef(cd sql.ColumnDef) (Column, error) {
	col := Column{Name: cd.Name, Type: value.ParseType(cd.Type), DeclType: cd.Type,
		NotNull: cd.NotNull, PrimaryKey: cd.PrimaryKey, Unique: cd.Unique, AutoIncrement: cd.AutoIncrement,
		NotNullOr: storedConflict(cd.NotNullOr)}
	if cd.Collate != "BINARY" {
		col.Collate = cd.Collate
	}
	if cd.AutoIncrement && !cd.PrimaryKey {
		return col, fmt.Errorf("bangdb: AUTOINCREMENT requires PRIMARY KEY")
	}
	if cd.Generated != nil {
		if cd.PrimaryKey || cd.Default != nil {
			return col, fmt.Errorf("bangdb: generated column %s cannot be a PRIMARY KEY or have a DEFAULT", cd.Name)
		}
		col.Generated = sql.FormatExpr(cd.Generated) // completed by the caller, which knows the table
	}
	if cd.Default != nil {
		col.DefaultSQL = sql.FormatExpr(cd.Default)
		if err := col.prepareDefault(); err != nil {
			return col, err
		}
		if _, err := (&compiler{}).compile(col.defExpr); err != nil {
			return col, fmt.Errorf("bangdb: invalid default for column %s: %w", cd.Name, err)
		}
		if v, ok := constValue(cd.Default); ok {
			if _, err := value.Coerce(v, col.Type); err != nil {
				return col, fmt.Errorf("bangdb: default for column %s: %w", cd.Name, err)
			}
		}
	}
	return col, nil
}

func (x *execCtx) dropTable(st *sql.DropTable) error {
	t := x.cat.findTable(st.Schema, st.Name)
	if t == nil {
		if x.cat.findView(st.Schema, st.Name) != nil {
			return fmt.Errorf("bangdb: %s is a view (use DROP VIEW)", st.Name)
		}
		if st.IfExists {
			return nil
		}
		return fmt.Errorf("bangdb: no such table: %s", st.Name)
	}
	if refs := x.cat.referencingTables(t); len(refs) > 0 {
		return fmt.Errorf("bangdb: cannot drop table %s: it is referenced by a foreign key of %s", t.Name, strings.Join(refs, ", "))
	}
	x.mutableCatalog(t.temp)
	in := x.cat.part(t.temp)
	t = in.table(t.Name)
	if err := x.dropTriggersOf(t.temp, t.Name); err != nil {
		return err
	}
	for _, ix := range t.indexes {
		if err := ix.kind.DropIndex(x.pages(t.temp), ix.Root); err != nil {
			return err
		}
		if err := x.forget(t.temp, indexKey(ix.Name)); err != nil {
			return err
		}
		delete(in.indexes, strings.ToLower(ix.Name))
	}
	if err := t.kind.Drop(x.pages(t.temp), t.Root); err != nil {
		return err
	}
	if err := x.forget(t.temp, tableKey(t.Name)); err != nil {
		return err
	}
	delete(in.tables, strings.ToLower(t.Name))
	delete(x.tx.rowids, t.key())
	if err := x.dropSequence(t); err != nil {
		return err
	}
	in.link()
	return nil
}

func (x *execCtx) createIndex(st *sql.CreateIndex) error {
	// The index belongs to the schema of its table.
	t, err := x.table(cmp.Or(st.TableSchema, st.Schema), st.Table)
	if err != nil {
		return err
	}
	if st.Schema != "" && t.temp != (st.Schema == "temp") {
		return fmt.Errorf("bangdb: index %s must be in the schema of its table", st.Name)
	}
	if x.cat.part(t.temp).index(st.Name) != nil {
		if st.IfNotExists {
			return nil
		}
		return fmt.Errorf("bangdb: index %s already exists", st.Name)
	}
	if err := reservedName(st.Name); err != nil {
		return err
	}
	n := len(st.Columns)
	cols, exprs, colls := make([]string, n), make([]string, n), make([]string, n)
	for k, name := range st.Columns {
		var e sql.Expr
		if k < len(st.Exprs) {
			e = st.Exprs[k]
		}
		if c, ok := e.(*sql.Collate); ok { // the collation of the key part
			colls[k], e = c.Name, c.X
			if r, ok := e.(*sql.ColumnRef); ok && r.Table == "" {
				name, e = r.Name, nil
			}
		}
		if e != nil {
			text, err := t.storedText(e)
			if err == nil {
				_, err = t.compileStored(e)
			}
			if err != nil {
				return fmt.Errorf("bangdb: expression of index %s: %w", st.Name, trimBangdb(err))
			}
			name, exprs[k] = text, text
		} else {
			i := t.ColIndex(name)
			if i < 0 {
				return fmt.Errorf("bangdb: no such column: %s.%s", t.Name, name)
			}
			name = t.Columns[i].Name
		}
		for i, c := range cols[:k] {
			if c == name && exprs[i] == exprs[k] && colls[i] == colls[k] {
				return fmt.Errorf("bangdb: %s listed twice in index %s", name, st.Name)
			}
		}
		cols[k] = name
	}
	if strings.Join(exprs, "") == "" {
		exprs = nil
	}
	if strings.Join(colls, "") == "" {
		colls = nil
	}
	where := ""
	if st.Where != nil {
		if err := validateCheck(st.Where); err != nil {
			return fmt.Errorf("bangdb: WHERE of index %s: %s", st.Name, strings.Replace(err.Error(), "CHECK constraints", "index conditions", 1))
		}
		where = sql.FormatExpr(st.Where)
		if _, err := compileCheck(t, where); err != nil {
			return fmt.Errorf("bangdb: WHERE of index %s: %w", st.Name, err)
		}
	}
	x.mutableCatalog(t.temp)
	if err := x.addIndex(&Index{Name: st.Name, temp: t.temp, Table: t.Name, Columns: cols, Exprs: exprs, Colls: colls, Unique: st.Unique, Where: where}); err != nil {
		return err
	}
	x.cat.part(t.temp).link()
	return nil
}

// addIndex creates the index tree, fills it from existing rows and stores it
// in the catalog. The catalog must already be mutable.
func (x *execCtx) addIndex(ix *Index) error {
	in := x.cat.part(ix.temp)
	t := in.table(ix.Table)
	if ix.dependsOnRules() {
		ix.Sem = indexSem
	}
	ix.resolve(t)
	root, err := t.kind.CreateIndex(x.pages(ix.temp))
	if err != nil {
		return err
	}
	ix.Root = root
	entries := x.index(ix)
	err = x.scanAll(t, func(rowid int64, row []any) (bool, error) {
		if err := x.checkUnique(t, ix, row, rowid); err != nil {
			return false, err
		}
		k, err := indexEntry(ix, row, rowid)
		if err != nil || k == nil {
			return err == nil, err
		}
		if err := entries.Put(k); err != nil {
			return false, err
		}
		return true, x.v.SpillPoint()
	})
	if err != nil {
		return err
	}
	if ix.Seq == 0 { // else it is rebuilt
		ix.Seq = 1
		for _, other := range in.indexes {
			if strings.EqualFold(other.Table, ix.Table) {
				ix.Seq = max(ix.Seq, other.Seq+1)
			}
		}
	}
	in.indexes[strings.ToLower(ix.Name)] = ix
	return x.save(ix.temp, indexKey(ix.Name), ix)
}

func (x *execCtx) dropIndex(st *sql.DropIndex) error {
	ix, _ := x.cat.findIndex(st.Schema, st.Name)
	if ix == nil {
		if st.IfExists {
			return nil
		}
		return fmt.Errorf("bangdb: no such index: %s", st.Name)
	}
	if ix.Auto {
		return fmt.Errorf("bangdb: index %s is associated with a UNIQUE or PRIMARY KEY constraint and cannot be dropped", ix.Name)
	}
	x.mutableCatalog(ix.temp)
	if err := ix.kind.DropIndex(x.pages(ix.temp), ix.Root); err != nil {
		return err
	}
	in := x.cat.part(ix.temp)
	delete(in.indexes, strings.ToLower(ix.Name))
	in.link()
	return x.forget(ix.temp, indexKey(ix.Name))
}
