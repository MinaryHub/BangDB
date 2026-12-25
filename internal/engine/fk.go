package engine

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/value"
)

// This file implements CHECK constraints, foreign keys and views.
//
// Foreign keys are always enforced. A child row whose key columns are all
// non-NULL must have a parent row with the same values in the referenced
// columns, which must be the parent's primary key or carry a UNIQUE
// constraint. As in SQLite this is checked at the end of the statement, or
// at COMMIT if the key is DEFERRABLE INITIALLY DEFERRED: a row found without
// a parent meanwhile is remembered (Tx.fkNow, Tx.fkLater) and looked at
// again. RESTRICT fails at once. The actions of ON DELETE and ON UPDATE,
// CASCADE, SET NULL and SET DEFAULT, fire the triggers of the child table.
//
// The referenced table may be created later (two tables can refer to each
// other): its columns are checked then, and until then only NULL can be
// stored in the key.

// maxFKDepth bounds nested views, WITH tables and the like, maxActionDepth
// chains of foreign key actions.
const (
	maxFKDepth     = 64
	maxActionDepth = 1000
)

var errFK = &constraintError{msg: "FOREIGN KEY constraint failed"}

// ---- CHECK ----

func (t *Table) compileChecks() {
	t.checkFns = t.checkFns[:0]
	for _, src := range t.Checks {
		f, err := compileCheck(t, src)
		if err != nil {
			err := fmt.Errorf("bangdb: CHECK constraint of %s: %w", t.Name, err)
			f = func(*env) (any, error) { return nil, err }
		}
		t.checkFns = append(t.checkFns, f)
	}
}

func compileCheck(t *Table, src string) (evalFn, error) {
	e, err := sql.ParseExpr(src)
	if err != nil {
		return nil, err
	}
	if err := validateCheck(e); err != nil {
		return nil, err
	}
	return (&compiler{sc: &scope{cols: tableScope(t, t.Name, 0, false)}}).compile(e)
}

func validateCheck(e sql.Expr) error {
	if hasAggregate(e) || containsSubquery(e) {
		return errors.New("subqueries and aggregate functions are not allowed in CHECK constraints")
	}
	var err error
	walk(e, func(n sql.Expr) {
		if _, ok := n.(*sql.Param); ok {
			err = errors.New("parameters are not allowed in CHECK constraints")
		}
	})
	return err
}

// checkRow evaluates the CHECK constraints of t; NULL counts as passing.
func checkRow(t *Table, row []any) error {
	if len(t.checkFns) == 0 {
		return nil
	}
	for i := range t.checkFns {
		if err := t.checkOne(i, row); err != nil {
			return err
		}
	}
	return nil
}

func (t *Table) checkOne(i int, row []any) error {
	v, err := t.checkFns[i](&env{row: append(row[:len(row):len(row)], nil)}) // hidden rowid unknown
	if err != nil || v == nil {
		return err
	}
	if ok, _ := value.Truthy(v); !ok {
		return constraintErr("CHECK constraint failed: %s", t.Checks[i])
	}
	return nil
}

// ---- foreign key definition ----

// buildForeignKeys validates the definitions of foreign keys of t (whose
// indexes already exist) and stores them in t.
func (x *execCtx) buildForeignKeys(t *Table, defs []sql.ForeignKey) error {
	for _, d := range defs {
		fk, err := t.foreignKey(d)
		if err != nil {
			return err
		}
		p := t
		if !strings.EqualFold(d.RefTable, t.Name) {
			p = x.cat.part(t.temp).table(d.RefTable)
		}
		if p == nil {
			if x.cat.part(t.temp).view(d.RefTable) != nil {
				return fmt.Errorf("bangdb: foreign key of %s references %s, which is a view", t.Name, d.RefTable)
			}
			fk.RefColumns = d.RefColumns // resolved when the table is created
		} else if err := fk.resolve(t, p); err != nil {
			return err
		}
		t.ForeignKeys = append(t.ForeignKeys, fk)
	}
	return nil
}

// foreignKey builds the key that d defines on t, without its parent.
func (t *Table) foreignKey(d sql.ForeignKey) (ForeignKey, error) {
	fk := ForeignKey{RefTable: d.RefTable, RefColumns: d.RefColumns, OnDelete: d.OnDelete, OnUpdate: d.OnUpdate, Deferred: d.Deferred}
	for _, name := range d.Columns {
		i := t.ColIndex(name)
		if i < 0 {
			return fk, fmt.Errorf("bangdb: unknown column %s in foreign key definition", name)
		}
		fk.Columns = append(fk.Columns, t.Columns[i].Name)
	}
	if n := len(fk.RefColumns); n > 0 && n != len(fk.Columns) {
		return fk, fmt.Errorf("bangdb: foreign key on %s has %d columns but references %d", t.Name, len(fk.Columns), n)
	}
	return fk, nil
}

// resolve checks fk, a key of t, against its parent table p and completes
// it.
func (fk *ForeignKey) resolve(t, p *Table) error {
	if p.kind.Volatile() && !t.kind.Volatile() {
		// After a restart the parent rows would be gone.
		return fmt.Errorf("bangdb: table %s cannot reference %s: a durable table cannot reference a memory table", t.Name, p.Name)
	}
	refs := fk.RefColumns
	if len(refs) == 0 {
		if refs = p.primaryKey(); refs == nil {
			return fmt.Errorf("bangdb: foreign key references table %s, which has no PRIMARY KEY", p.Name)
		}
	}
	fk.RefTable, fk.RefColumns = p.Name, nil
	for _, name := range refs {
		i := p.ColIndex(name)
		if i < 0 {
			return fmt.Errorf("bangdb: foreign key references unknown column %s.%s", p.Name, name)
		}
		fk.RefColumns = append(fk.RefColumns, p.Columns[i].Name)
	}
	if len(fk.RefColumns) != len(fk.Columns) {
		return fmt.Errorf("bangdb: foreign key on %s has %d columns but references %d", t.Name, len(fk.Columns), len(fk.RefColumns))
	}
	if !p.isKey(fk.RefColumns) {
		return fmt.Errorf("bangdb: foreign key references %s(%s), which is not a PRIMARY KEY or UNIQUE", p.Name, strings.Join(fk.RefColumns, ", "))
	}
	return nil
}

// resolveChildren completes the foreign keys that were waiting for the new
// table p.
func (x *execCtx) resolveChildren(p *Table) error {
	for _, t := range x.cat.part(p.temp).tables {
		changed := false
		for i := range t.ForeignKeys {
			fk := &t.ForeignKeys[i]
			if t == p || !strings.EqualFold(fk.RefTable, p.Name) {
				continue
			}
			if err := fk.resolve(t, p); err != nil {
				return fmt.Errorf("bangdb: table %s was created before %s: %w", t.Name, p.Name, trimBangdb(err))
			}
			changed = true
		}
		if changed {
			if err := x.save(t.temp, tableKey(t.Name), t); err != nil {
				return err
			}
		}
	}
	return nil
}

// primaryKey returns the primary key column names, or nil.
func (t *Table) primaryKey() []string {
	if len(t.PrimaryKey) > 0 {
		return t.PrimaryKey
	}
	for _, c := range t.Columns {
		if c.PrimaryKey {
			return []string{c.Name}
		}
	}
	return nil
}

// isKey reports whether cols are the rowid column or a UNIQUE index of t.
func (t *Table) isKey(cols []string) bool {
	return t.RowidCol >= 0 && sameColumns(cols, []string{t.Columns[t.RowidCol].Name}) || t.uniqueIndex(cols) != nil
}

func (t *Table) uniqueIndex(cols []string) *Index {
	for _, ix := range t.indexes {
		if ix.Unique && ix.Where == "" && !ix.hasExpr() && ix.Colls == nil && sameColumns(cols, ix.Columns) {
			return ix
		}
	}
	return nil
}

// ---- enforcement: child side ----

// fkCheck is a foreign key that has to be looked at again: the key of row
// rowid had no parent, or (vals set) the parent of the rows with key vals
// was removed.
type fkCheck struct {
	child string
	temp  bool // child is a TEMP table
	fk    int  // position in the table's ForeignKeys
	rowid int64
	vals  []any
}

// recheck remembers c for the end of the statement or transaction.
func (x *execCtx) recheck(fk *ForeignKey, c fkCheck) error {
	switch {
	case x.tx == nil:
		return errFK
	case fk.Deferred || x.tx.deferAllFKs:
		x.tx.fkLater = append(x.tx.fkLater, c)
	default:
		x.tx.fkNow = append(x.tx.fkNow, c)
	}
	return nil
}

// verifyForeignKeys fails if one of the checks still finds a row without a
// parent.
func (x *execCtx) verifyForeignKeys(checks []fkCheck) error {
	for _, c := range checks {
		if err := x.tick(); err != nil {
			return err
		}
		t := x.cat.part(c.temp).table(c.child)
		if t == nil || c.fk >= len(t.ForeignKeys) {
			continue // dropped
		}
		fk := &t.ForeignKeys[c.fk]
		if c.vals == nil {
			row, ok, err := x.getRow(t, c.rowid)
			if err != nil {
				return err
			}
			if ok {
				if ok, err = x.hasParent(t, fk, row); err != nil {
					return err
				} else if !ok {
					return errFK
				}
			}
			continue
		}
		if p := x.cat.part(t.temp).table(fk.RefTable); p != nil {
			if ok, err := x.parentExists(p, fk.RefColumns, c.vals); err != nil {
				return err
			} else if ok {
				continue
			}
		}
		kids, err := x.children(t, fk, c.vals, 1)
		if err != nil {
			return err
		}
		if len(kids) > 0 {
			return errFK
		}
	}
	return nil
}

// checkParents looks for the parents of row, which is row rowid of t. For an
// update, old is the previous row and only changed keys are checked.
func (x *execCtx) checkParents(t *Table, rowid int64, row, old []any) error {
	if len(t.ForeignKeys) == 0 || x.tx != nil && x.tx.deferFK {
		return nil // deferFK: checked at the end of an import
	}
	pending := x.tx != nil && len(x.tx.fkNow)+len(x.tx.fkLater) > 0
	for i := range t.ForeignKeys {
		fk := &t.ForeignKeys[i]
		// With checks pending, an unchanged key may be one of them, under
		// the row's old id.
		if old != nil && !pending && !keyChanged(fk.cols, old, row) {
			continue
		}
		ok, err := x.hasParent(t, fk, row)
		if err != nil {
			return err
		}
		if !ok {
			if err := x.recheck(fk, fkCheck{child: t.Name, temp: t.temp, fk: i, rowid: rowid}); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkRowParents fails if row of t has a foreign key without a parent.
func (x *execCtx) checkRowParents(t *Table, row []any) error {
	for i := range t.ForeignKeys {
		if ok, err := x.hasParent(t, &t.ForeignKeys[i], row); err != nil {
			return err
		} else if !ok {
			return errFK
		}
	}
	return nil
}

func (x *execCtx) hasParent(t *Table, fk *ForeignKey, row []any) (bool, error) {
	vals, ok := fkValues(row, fk.cols)
	if !ok {
		return true, nil // MATCH SIMPLE: a NULL column disables the check
	}
	p := x.cat.part(t.temp).table(fk.RefTable)
	if p == nil {
		return false, nil
	}
	if p == t && sameValues(vals, fkValues2(row, t, fk.RefColumns)) {
		return true, nil // its own parent
	}
	return x.parentExists(p, fk.RefColumns, vals)
}

func fkValues(row []any, cols []int) ([]any, bool) {
	vals := make([]any, len(cols))
	for i, c := range cols {
		if row[c] == nil {
			return nil, false
		}
		vals[i] = row[c]
	}
	return vals, true
}

// fkValues2 extracts the named columns of row in t.
func fkValues2(row []any, t *Table, names []string) []any {
	vals := make([]any, len(names))
	for i, n := range names {
		vals[i] = row[t.ColIndex(n)]
	}
	return vals
}

func sameValues(a, b []any) bool {
	for i := range a {
		if a[i] == nil || b[i] == nil || !bytes.Equal(value.AppendKey(nil, a[i]), value.AppendKey(nil, b[i])) {
			return false
		}
	}
	return true
}

func (x *execCtx) parentExists(p *Table, cols []string, vals []any) (bool, error) {
	tmp := make([]any, len(p.Columns))
	for i, n := range cols {
		c := p.ColIndex(n)
		v, err := value.Coerce(vals[i], p.Columns[c].Type)
		if err != nil {
			return false, nil
		}
		tmp[c] = v
	}
	if p.RowidCol >= 0 && len(cols) == 1 && strings.EqualFold(cols[0], p.Columns[p.RowidCol].Name) {
		id, ok := tmp[p.RowidCol].(int64)
		if !ok {
			return false, nil
		}
		_, found, err := x.getRow(p, id)
		return found, err
	}
	ix := p.uniqueIndex(cols)
	if ix == nil {
		return false, errFK
	}
	_, found, err := x.findKey(p, ix, tmp, math.MinInt64)
	return found, err
}

// ---- enforcement: parent side ----

// children returns the rows of child whose foreign key fk holds vals; at
// most limit of them if it is not 0.
func (x *execCtx) children(child *Table, fk *ForeignKey, vals []any, limit int) ([]target, error) {
	var out []target
	add := func(rowid int64) error {
		row, ok, err := x.getRow(child, rowid)
		if err == nil && ok {
			// Recheck: a truncated index key or a collation can match
			// other values.
			if cv, ok := fkValues(row, fk.cols); ok && sameValues(cv, vals) {
				out = append(out, target{rowid: rowid, row: row})
			}
		}
		return err
	}
	// An index whose leading columns are the foreign key columns.
	for _, ix := range child.indexes {
		if ix.Where != "" || ix.hasExpr() || ix.Colls != nil || len(ix.cols) < len(fk.cols) || !sameColumns(ix.Columns[:len(fk.cols)], fk.Columns) {
			continue
		}
		var prefix []byte
		for i, c := range ix.cols[:len(fk.cols)] {
			for j, fc := range fk.cols {
				if fc == c {
					prefix = value.AppendKey(prefix, foldValue(vals[j], ix.colls[i]))
				}
			}
		}
		if len(fk.cols) == len(ix.cols) {
			prefix, _ = truncKey(prefix)
		} else {
			prefix, _ = groupKey(prefix)
		}
		var ids []int64
		c := x.index(ix).Seek(prefix)
		for ; c.Valid() && bytes.HasPrefix(c.Key(), prefix); c.Next() {
			if err := x.tick(); err != nil {
				return nil, err
			}
			k := c.Key()
			ids = append(ids, value.DecodeRowID(k[len(k)-8:]))
		}
		if err := c.Err(); err != nil {
			return nil, err
		}
		for _, id := range ids {
			if err := add(id); err != nil {
				return nil, err
			}
			if limit > 0 && len(out) >= limit {
				break
			}
		}
		return out, nil
	}
	// No usable index: scan the child table.
	err := x.scanAll(child, func(rowid int64, row []any) (bool, error) {
		if cv, ok := fkValues(row, fk.cols); ok && sameValues(cv, vals) {
			out = append(out, target{rowid: rowid, row: row})
		}
		return limit == 0 || len(out) < limit, nil
	})
	return out, err
}

// removeRow deletes a row and applies the ON DELETE actions of foreign keys
// referencing it.
func (x *execCtx) removeRow(t *Table, rowid int64, row []any) error {
	if err := x.deleteRow(t, rowid, row); err != nil {
		return err
	}
	x.closureChanged(t, row)
	if len(t.referencedBy) == 0 {
		return nil
	}
	return x.keyGone(t, row, nil)
}

// parentUpdated applies the ON UPDATE actions after a row of t changed from
// old to newRow.
func (x *execCtx) parentUpdated(t *Table, old, newRow []any) error {
	if len(t.referencedBy) == 0 {
		return nil
	}
	return x.keyGone(t, old, newRow)
}

// keyGone handles the rows that refer to old, a row of t that was deleted
// or (newRow set) changed.
func (x *execCtx) keyGone(t *Table, old, newRow []any) error {
	err := x.keyActions(t, old, newRow)
	if haltAction(err) == "FAIL" {
		// A trigger stopped the actions and what they did stays, unless
		// rows still refer to the key.
		for _, ref := range t.referencedBy {
			if vals, ok := fkValues(old, refCols(t, ref.fk)); ok {
				if e := x.recheck(ref.fk, fkCheck{child: ref.child.Name, temp: t.temp, fk: ref.child.fkIndex(ref.fk), vals: vals}); e != nil {
					return e
				}
			}
		}
	}
	return err
}

func (x *execCtx) keyActions(t *Table, old, newRow []any) error {
	x.actionDepth++
	defer func() { x.actionDepth-- }()
	if x.actionDepth > maxActionDepth {
		return errors.New("bangdb: too many levels of foreign key actions")
	}
	for _, ref := range t.referencedBy {
		pcols := refCols(t, ref.fk)
		vals, ok := fkValues(old, pcols)
		if !ok {
			continue
		}
		action := ref.fk.OnDelete
		if newRow != nil {
			action = ref.fk.OnUpdate
			if nv, ok := fkValues(newRow, pcols); ok && sameValues(vals, nv) {
				continue // referenced key unchanged
			}
		}
		if action == "RESTRICT" && x.tx != nil && x.tx.deferAllFKs {
			action = "NO ACTION" // PRAGMA defer_foreign_keys includes it, as in SQLite
		}
		limit := 0
		if action == "" || action == "NO ACTION" || action == "RESTRICT" {
			limit = 1
		}
		kids, err := x.children(ref.child, ref.fk, vals, limit)
		if err != nil {
			return err
		}
		if limit > 0 {
			if len(kids) == 0 {
				continue
			}
			if action == "RESTRICT" {
				return errFK
			}
			if x.tx != nil && x.tx.deferFK {
				continue
			}
			if err := x.recheck(ref.fk, fkCheck{child: ref.child.Name, temp: t.temp, fk: ref.child.fkIndex(ref.fk), vals: vals}); err != nil {
				return err
			}
			continue
		}
		for _, k := range kids {
			// An action before may have removed or changed the row.
			cur, ok, err := x.getRow(ref.child, k.rowid)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			if cv, ok := fkValues(cur, ref.fk.cols); !ok || !sameValues(cv, vals) {
				continue
			}
			if action == "CASCADE" && newRow == nil {
				if err := x.eraseRow(ref.child, "", k.rowid, cur, nil); err != nil {
					return err
				}
				continue
			}
			upd := append([]any(nil), cur...)
			for i, c := range ref.fk.cols {
				switch action {
				case "CASCADE":
					upd[c] = newRow[pcols[i]]
				case "SET NULL":
					upd[c] = nil
				case "SET DEFAULT":
					if upd[c], err = x.defaultValue(ref.child, c); err != nil {
						return err
					}
				}
			}
			if _, err := x.changeRow(ref.child, "ABORT", k.rowid, cur, upd, ref.fk.cols, nil); err != nil {
				return err
			}
			if action != "SET DEFAULT" {
				continue
			}
			if dv, ok := fkValues(upd, ref.fk.cols); ok && sameValues(dv, vals) {
				// The default is the key that is gone: the row has not changed.
				if err := x.recheck(ref.fk, fkCheck{child: ref.child.Name, temp: t.temp, fk: ref.child.fkIndex(ref.fk), vals: vals}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// defaultValue evaluates the default of column i of t.
func (x *execCtx) defaultValue(t *Table, i int) (any, error) {
	if t.Columns[i].defExpr == nil {
		return nil, nil
	}
	f, err := (&compiler{x: x}).compile(t.Columns[i].defExpr)
	if err != nil {
		return nil, err
	}
	return f(x.newEnv(0))
}

func (t *Table) fkIndex(fk *ForeignKey) int {
	for i := range t.ForeignKeys {
		if fk == &t.ForeignKeys[i] {
			return i
		}
	}
	return -1
}

// refCols returns the positions in parent t of the columns fk references.
func refCols(t *Table, fk *ForeignKey) []int {
	out := make([]int, len(fk.RefColumns))
	for i, n := range fk.RefColumns {
		out[i] = t.ColIndex(n)
	}
	return out
}

func keyChanged(cols []int, old, newRow []any) bool {
	for _, c := range cols {
		if !bytes.Equal(value.AppendKey(nil, old[c]), value.AppendKey(nil, newRow[c])) {
			return true
		}
	}
	return false
}

// ---- DDL helpers ----

// referencingTables lists other tables with a foreign key to t.
func (c *schema) referencingTables(t *Table) []string {
	var out []string
	for _, ref := range t.referencedBy {
		if ref.child != t {
			out = append(out, ref.child.Name)
		}
	}
	return out
}

// columnInUse explains why column i of t cannot be dropped, or returns "".
func columnInUse(t *Table, i int) string {
	name := t.Columns[i].Name
	for _, fk := range t.ForeignKeys {
		for _, c := range fk.cols {
			if c == i {
				return "it is part of a foreign key"
			}
		}
	}
	for _, ref := range t.referencedBy {
		for _, n := range ref.fk.RefColumns {
			if strings.EqualFold(n, name) {
				return "it is referenced by a foreign key of " + ref.child.Name
			}
		}
	}
	for _, src := range t.Checks {
		if e, err := sql.ParseExpr(src); err == nil && refersTo(e, name) {
			return "it is used by a CHECK constraint"
		}
	}
	for _, ix := range t.indexes {
		if e, err := sql.ParseExpr(ix.Where); ix.Where != "" && err == nil && refersTo(e, name) {
			return "it is used by the WHERE of index " + ix.Name
		}
		for _, src := range ix.Exprs {
			if e, err := sql.ParseExpr(src); src != "" && err == nil && refersTo(e, name) {
				return "it is used by an expression of index " + ix.Name + " (drop the index first)"
			}
		}
	}
	for _, c := range t.Columns {
		if e, err := sql.ParseExpr(c.Generated); c.Generated != "" && err == nil && refersTo(e, name) {
			return "it is used by generated column " + c.Name
		}
	}
	return ""
}

func refersTo(e sql.Expr, col string) bool {
	found := false
	walk(e, func(n sql.Expr) {
		if r, ok := n.(*sql.ColumnRef); ok && strings.EqualFold(r.Name, col) {
			found = true
		}
	})
	return found
}

// renameInChecks rewrites column references in the CHECK constraints of t.
func renameInChecks(t *Table, old, new string) {
	for i, src := range t.Checks {
		t.Checks[i] = renameInExpr(src, old, new)
	}
}

// renameInExpr rewrites column references in a stored SQL expression.
func renameInExpr(src, old, new string) string {
	e, err := sql.ParseExpr(src)
	if err != nil {
		return src
	}
	walk(e, func(n sql.Expr) {
		if r, ok := n.(*sql.ColumnRef); ok && strings.EqualFold(r.Name, old) {
			r.Name = new
		}
	})
	return sql.FormatExpr(e)
}

func renameIn(names []string, old, new string) {
	for i, n := range names {
		if strings.EqualFold(n, old) {
			names[i] = new
		}
	}
}

// ---- views ----

func (x *execCtx) createView(st *sql.CreateView) error {
	temp, err := isTemp(st.Temp, st.Schema)
	if err != nil {
		return err
	}
	in := x.cat.part(temp)
	if in.view(st.Name) != nil && !st.OrReplace {
		if st.IfNotExists {
			return nil
		}
		return fmt.Errorf("bangdb: view %s already exists", st.Name)
	}
	if in.table(st.Name) != nil {
		return fmt.Errorf("bangdb: there is already a table named %s", st.Name)
	}
	if err := reservedName(st.Name); err != nil {
		return err
	}
	if _, n, err := sql.Parse(st.SQL); err != nil {
		return err
	} else if n > 0 {
		return errors.New("bangdb: parameters are not allowed in views")
	}
	v := &View{Name: st.Name, Columns: st.Columns, SQL: st.SQL, temp: temp}
	if err := v.prepare(); err != nil {
		return err
	}
	y := *x
	if !temp {
		y.withoutTemp()
	}
	r, err := y.prepareSelect(v.sel)
	if err != nil {
		return err
	}
	if len(v.Columns) > 0 && len(v.Columns) != len(r.p.cols) {
		return fmt.Errorf("bangdb: view %s has %d column names but the SELECT returns %d columns", v.Name, len(v.Columns), len(r.p.cols))
	}
	x.mutableCatalog(temp)
	x.cat.part(temp).views[strings.ToLower(v.Name)] = v
	if st.OrReplace {
		if _, err := x.viewShape(v); err != nil { // it might refer to itself now
			return err
		}
	}
	return x.save(temp, viewKey(v.Name), v)
}

func (x *execCtx) dropView(st *sql.DropView) error {
	v := x.cat.findView(st.Schema, st.Name)
	if v == nil {
		if x.cat.findTable(st.Schema, st.Name) != nil {
			return fmt.Errorf("bangdb: %s is a table (use DROP TABLE)", st.Name)
		}
		if st.IfExists {
			return nil
		}
		return fmt.Errorf("bangdb: no such view: %s", st.Name)
	}
	x.mutableCatalog(v.temp)
	if err := x.dropTriggersOf(v.temp, v.Name); err != nil {
		return err
	}
	delete(x.cat.part(v.temp).views, strings.ToLower(v.Name))
	return x.forget(v.temp, viewKey(v.Name))
}

// viewShape describes the columns of view v as a table with its name.
func (x *execCtx) viewShape(v *View) (*Table, error) {
	y := *x
	y.outer, y.ctes = nil, nil
	if !v.temp {
		y.withoutTemp()
	}
	run, err := y.prepareSelect(v.sel)
	if err != nil {
		return nil, fmt.Errorf("bangdb: view %s: %w", v.Name, err)
	}
	names := run.p.cols
	if len(v.Columns) == len(names) {
		names = v.Columns
	}
	t := virtualTable(v.Name, names, run.p.outTypes, run.p.colls)
	t.temp = v.temp
	return t, nil
}

// viewTable runs view v and returns it as a virtual table.
func (x *execCtx) viewTable(v *View, alias string, filters ...derivedFilter) (*Table, [][]any, []derivedFilter, error) {
	x.fkDepth++
	defer func() { x.fkDepth-- }()
	if x.fkDepth > maxFKDepth {
		return nil, nil, nil, fmt.Errorf("bangdb: view %s is nested too deeply (or refers to itself)", v.Name)
	}
	outer, ctes := x.outer, x.ctes
	x.outer, x.ctes = nil, nil // a view never sees the enclosing query
	if !v.temp {
		defer x.withoutTemp()()
	}
	res, pushed, err := x.execPushed(v.sel, v.Columns, filters)
	x.outer, x.ctes = outer, ctes
	if err != nil {
		return nil, nil, nil, fmt.Errorf("bangdb: view %s: %w", v.Name, err)
	}
	names := res.Columns
	if len(v.Columns) > 0 {
		if len(v.Columns) != len(names) {
			return nil, nil, nil, fmt.Errorf("bangdb: view %s has %d column names but the SELECT returns %d columns", v.Name, len(v.Columns), len(names))
		}
		names = v.Columns
	}
	return virtualTable(alias, names, res.outTypes, res.colls), notNil(res.Rows), pushed, nil
}

// DescribeView renders a view as SQL, or "" if there is none.
func (c *schema) DescribeView(name string) string {
	v := c.view(name)
	if v == nil {
		return ""
	}
	cols := ""
	if len(v.Columns) > 0 {
		cols = " (" + quoteIdents(v.Columns) + ")"
	}
	return fmt.Sprintf("CREATE VIEW %s%s AS %s;", sql.QuoteIdent(v.Name), cols, v.SQL)
}
