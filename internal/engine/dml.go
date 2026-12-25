package engine

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/store"
	"github.com/knoxxr/bangdb/internal/value"
)

// INSERT, UPDATE and DELETE.

// tableScope is the scope of one table's columns plus its hidden rowid.
func tableScope(t *Table, alias string, level int, qualifiedOnly bool) []scopeCol {
	alias = strings.ToLower(alias)
	var cols []scopeCol
	for i, c := range t.Columns {
		typ := c.Type
		if c.outType != "" {
			typ = c.outType
		}
		cols = append(cols, scopeCol{table: alias, name: strings.ToLower(c.Name), level: level, hidden: qualifiedOnly, coll: c.Collate, typ: typ, rowid: i == t.RowidCol})
	}
	return append(cols, scopeCol{table: alias, name: "rowid", level: level, hidden: true, typ: value.Integer, rowid: true})
}

// dmlTable finds the table that an INSERT, UPDATE or DELETE changes. view is
// set for a view with INSTEAD OF triggers for the event; t then describes
// its columns.
func (x *execCtx) dmlTable(sch, name, event string) (t *Table, view bool, err error) {
	if v := x.cat.findView(sch, name); v != nil {
		if t, err = x.viewShape(v); err != nil {
			return nil, false, err
		}
		if len(x.withTemp().tableTriggers(t, "INSTEAD OF", event)) > 0 {
			return t, true, nil
		}
	}
	t, err = x.table(sch, name)
	return t, false, err
}

// column finds the column that a statement assigns to. The rowid can be
// assigned if it is a column.
func (t *Table) assignable(name, verb string) (int, error) {
	i := t.ColIndex(name)
	if i < 0 {
		switch strings.ToLower(name) {
		case "rowid", "_rowid_", "oid":
			if i = t.RowidCol; i >= 0 {
				return i, nil
			}
		}
		return -1, fmt.Errorf("bangdb: table %s has no column named %s", t.Name, name)
	}
	if t.Columns[i].Generated != "" {
		return -1, fmt.Errorf("bangdb: cannot %s generated column %s", verb, t.Columns[i].Name)
	}
	return i, nil
}

// ---- RETURNING ----

// returning evaluates a RETURNING list for changed rows.
type returning struct {
	cols  []string
	types []string
	fns   []evalFn
	e     *env
}

func (x *execCtx) compileReturning(t *Table, alias string, items []sql.SelectItem) (*returning, error) {
	if len(items) == 0 {
		return nil, nil
	}
	sc := &scope{cols: tableScope(t, alias, 0, false), outer: x.outer}
	c := &compiler{x: x, sc: sc}
	r := &returning{e: x.newEnv(len(sc.cols))}
	for _, it := range items {
		if it.Star {
			if it.StarTable != "" && !strings.EqualFold(it.StarTable, alias) {
				return nil, fmt.Errorf("bangdb: no such table: %s", it.StarTable)
			}
			for i, col := range t.Columns {
				i := i
				r.cols, r.types = append(r.cols, col.Name), append(r.types, col.DeclType)
				r.fns = append(r.fns, func(e *env) (any, error) { return e.row[i], nil })
			}
			continue
		}
		if x.hasAggregate(it.Expr) {
			return nil, errors.New("bangdb: aggregate functions are not allowed in RETURNING")
		}
		f, err := c.compile(it.Expr)
		if err != nil {
			return nil, err
		}
		typ := ""
		if ref, ok := it.Expr.(*sql.ColumnRef); ok {
			if i, err := sc.resolve(ref.Table, ref.Name); err == nil && i < len(t.Columns) {
				typ = t.Columns[i].DeclType
			}
		}
		r.cols, r.types = append(r.cols, outputName(it)), append(r.types, typ)
		r.fns = append(r.fns, f)
	}
	return r, nil
}

// result starts the statement's result.
func (r *returning) result() Result {
	if r == nil {
		return Result{}
	}
	return Result{Columns: r.cols, Types: r.types}
}

// add appends the RETURNING values of one row to res.
func (r *returning) add(res *Result, rowid int64, row []any) error {
	if r == nil {
		return nil
	}
	copy(r.e.row, row)
	r.e.row[len(row)] = rowid
	out := make([]any, len(r.fns))
	for i, f := range r.fns {
		v, err := f(r.e)
		if err != nil {
			return err
		}
		out[i] = v
	}
	res.Rows = append(res.Rows, out)
	return nil
}

// ---- conflicts ----

// conflict is an existing row that clashes with a new row.
type conflict struct {
	rowid int64
	ix    *Index // the unique index it clashes in, or nil for the rowid
}

// conflicts lists the rows other than self that share a key with row.
func (x *execCtx) conflicts(t *Table, row []any, self int64) ([]conflict, error) {
	var out []conflict
	if t.RowidCol >= 0 && row[t.RowidCol] != nil {
		if id := row[t.RowidCol].(int64); id != self {
			if _, ok, err := x.getRow(t, id); err != nil {
				return nil, err
			} else if ok {
				out = append(out, conflict{id, nil})
			}
		}
	}
	for _, ix := range t.uniques {
		if ix.hasNull(row) {
			continue
		}
		if ok, err := ix.covers(row); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		id, found, err := x.findKey(t, ix, row, self)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, conflict{id, ix})
		}
	}
	return out, nil
}

// noRow is no row's id, for conflicts of a new row.
const noRow = math.MinInt64

// or returns the conflict handling for c in a statement with OR or.
func (c conflict) or(t *Table, or string) string {
	switch {
	case or != "":
		return or
	case c.ix == nil:
		return t.RowidOr
	}
	return c.ix.Or
}

// mayConflict reports whether a statement with OR or does something else
// than fail when a key of t is violated.
func (t *Table) mayConflict(or string) bool { return or == "" && t.keyOr || or != "" && or != "ABORT" }

// replaces reports whether a statement with OR or can delete rows of t that
// it conflicts with.
func (t *Table) replaces(or string) bool { return or == "" && t.keyOr || or == "REPLACE" }

// settle handles the clashes of a new row: rows are deleted for REPLACE, but
// only if no other key makes the statement skip the row or fail. As in
// SQLite deleting them fires no triggers, but foreign key actions apply.
func (x *execCtx) settle(t *Table, or string, clashes []conflict) (skip bool, err error) {
	for _, cf := range clashes {
		if cf.or(t, or) == "REPLACE" {
			continue
		}
		if cf.ix == nil {
			return violated(t.rowidViolated(), or)
		}
		return violated(cf.ix.violated(t), or)
	}
	for _, cf := range clashes {
		// It may clash in several keys, or be gone by a foreign key action.
		old, ok, err := x.getRow(t, cf.rowid)
		if err != nil {
			return false, err
		}
		if !ok {
			continue
		}
		if x.recursiveTriggers() { // as in SQLite, only then with DELETE triggers
			err = x.eraseRow(t, "REPLACE", cf.rowid, old, nil)
		} else {
			err = x.removeRow(t, cf.rowid, old)
		}
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

// replaceNulls gives NOT NULL columns that are NULL their default if the
// conflict handling is REPLACE.
func (x *execCtx) replaceNulls(t *Table, row []any, or string) error {
	if or != "" && or != "REPLACE" {
		return nil
	}
	for i, c := range t.Columns {
		if row[i] != nil || !c.NotNull || c.defExpr == nil || or == "" && c.NotNullOr != "REPLACE" {
			continue
		}
		var err error
		if row[i], err = x.defaultValue(t, i); err != nil {
			return err
		}
	}
	return nil
}

// ignorable reports whether OR IGNORE skips the row that failed with err: a
// key, NOT NULL or CHECK violation, but not a foreign key.
func ignorable(err error) bool {
	var c *constraintError
	return errors.As(err, &c) && c != errFK
}

func sameColumns(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		found := false
		for _, y := range b {
			found = found || strings.EqualFold(x, y)
		}
		if !found {
			return false
		}
	}
	return true
}

// upsert is a compiled ON CONFLICT clause.
type upsert struct {
	any       bool // no target: any conflict
	rowid     bool
	indexes   []*Index
	doNothing bool
	sets      []colSet
	where     evalFn
	e         *env
}

type colSet struct {
	col int
	fn  evalFn
}

func (u *upsert) matches(c conflict) bool {
	if u.any {
		return true
	}
	if c.ix == nil {
		return u.rowid
	}
	for _, ix := range u.indexes {
		if ix == c.ix {
			return true
		}
	}
	return false
}

// compileUpsert compiles the ON CONFLICT clauses of an INSERT into t.
func (x *execCtx) compileUpsert(t *Table, alias string, oc *sql.OnConflict) ([]*upsert, error) {
	var out []*upsert
	for ; oc != nil; oc = oc.Next {
		u := &upsert{any: len(oc.Target) == 0, doNothing: oc.DoNothing}
		if !u.any {
			if err := t.conflictTarget(u, oc); err != nil {
				return nil, err
			}
		}
		out = append(out, u)
		if u.doNothing {
			continue
		}
		sc := &scope{cols: append(tableScope(t, alias, 0, false), tableScope(t, "excluded", 1, true)...), outer: x.outer}
		c := &compiler{x: x, sc: sc}
		u.e = x.newEnv(len(sc.cols))
		for _, a := range oc.Sets {
			i, err := t.assignable(a.Column, "UPDATE")
			if err != nil {
				return nil, err
			}
			f, err := c.compile(a.Value)
			if err != nil {
				return nil, err
			}
			u.sets = append(u.sets, colSet{i, f})
		}
		if oc.Where != nil {
			var err error
			if u.where, err = c.compile(oc.Where); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// conflictTarget finds the keys that ON CONFLICT (...) [WHERE ...] means.
func (t *Table) conflictTarget(u *upsert, oc *sql.OnConflict) error {
	parts, colls := make([]string, len(oc.Target)), map[string]string{}
	exprs := false
	for i, name := range oc.Target {
		var e sql.Expr
		if i < len(oc.TargetExprs) {
			e = oc.TargetExprs[i]
		}
		coll := ""
		if c, ok := e.(*sql.Collate); ok {
			coll, e = c.Name, c.X
			if r, ok := e.(*sql.ColumnRef); ok && r.Table == "" {
				name, e = r.Name, nil
			}
		}
		parts[i] = name
		if e != nil {
			text, err := t.storedText(e)
			if err != nil {
				return err
			}
			parts[i], exprs = text, true
		} else if k := t.RowidCol; k >= 0 && t.ColIndex(name) < 0 {
			switch strings.ToLower(name) {
			case "rowid", "_rowid_", "oid":
				parts[i] = t.Columns[k].Name
			}
		}
		if coll != "" {
			colls[strings.ToLower(parts[i])] = indexCollation(coll)
		}
	}
	u.rowid = !exprs && t.RowidCol >= 0 && sameColumns(parts, []string{t.Columns[t.RowidCol].Name})
	where := ""
	if oc.TargetWhere != nil {
		where = sql.FormatExprCols(oc.TargetWhere, func(r *sql.ColumnRef) string { return t.columnText(r.Name) })
	}
	for _, ix := range t.indexes {
		if !ix.Unique || !sameColumns(parts, ix.Columns) {
			continue
		}
		same := true
		for k, name := range ix.Columns {
			if coll, ok := colls[strings.ToLower(name)]; ok && coll != ix.colls[k] {
				same = false
			}
		}
		if !same {
			continue
		}
		if ix.Where != "" && where != "" {
			if e, err := sql.ParseExpr(ix.Where); err != nil ||
				sql.FormatExprCols(e, func(r *sql.ColumnRef) string { return t.columnText(r.Name) }) != where {
				continue
			}
		}
		u.indexes = append(u.indexes, ix)
	}
	if !u.rowid && len(u.indexes) == 0 {
		return errors.New("bangdb: ON CONFLICT target does not match any PRIMARY KEY or UNIQUE constraint")
	}
	return nil
}

// ---- INSERT ----

func (x *execCtx) execInsert(st *sql.Insert) (Result, error) {
	or := cmp.Or(x.or, st.Or)
	var t *Table
	var res Result
	fail := func(err error) (Result, error) {
		if haltAction(err) == "FAIL" && t.kind != nil {
			// The rows so far stay, but the one that failed uses up no id.
			delete(x.tx.rowids, t.key())
			if last, ok, e := x.rows(t).Last(); e != nil {
				return res, e
			} else if ok {
				if e := x.recordSequence(t, last); e != nil {
					return res, e
				}
			}
		}
		return res, err
	}
	t, view, err := x.dmlTable(st.Schema, st.Table, "INSERT")
	if err != nil {
		return fail(err)
	}
	alias := st.Alias
	if alias == "" {
		alias = t.Name
	}
	positions := make([]int, 0, len(t.Columns))
	given := make([]bool, len(t.Columns))
	switch {
	case st.DefaultValues:
	case len(st.Columns) == 0:
		positions = t.storedColumns()
	default:
		for _, name := range st.Columns {
			i, err := t.assignable(name, "INSERT into")
			if err != nil {
				return fail(err)
			}
			if given[i] {
				return fail(fmt.Errorf("bangdb: column %s specified more than once", name))
			}
			given[i] = true
			positions = append(positions, i)
		}
	}
	for _, i := range positions {
		given[i] = true
	}
	// Defaults for the columns that are not given.
	defaults := make([]evalFn, len(t.Columns))
	for i, c := range t.Columns {
		if c.defExpr != nil && !given[i] {
			if defaults[i], err = (&compiler{x: x}).compile(c.defExpr); err != nil {
				return fail(err)
			}
		}
	}
	e := x.newEnv(0)

	// Source rows: evaluated completely before anything is inserted, so
	// INSERT INTO t SELECT ... FROM t sees the table as it was.
	src, err := x.insertSource(st, len(positions), e)
	if err != nil {
		return fail(err)
	}
	ret, err := x.compileReturning(t, alias, st.Returning)
	if err != nil {
		return fail(err)
	}
	if view && st.OnConflict != nil {
		return fail(fmt.Errorf("bangdb: cannot use ON CONFLICT with view %s", t.Name))
	}
	ups, err := x.compileUpsert(t, alias, st.OnConflict)
	if err != nil {
		return fail(err)
	}

	before := !view && len(x.withTemp().tableTriggers(t, "BEFORE", "INSERT")) > 0
	res = ret.result()
	x.changing = true
	for _, vals := range src {
		if err := x.tick(); err != nil {
			return fail(err)
		}
		row := make([]any, len(t.Columns))
		for j, v := range vals {
			row[positions[j]] = v
		}
		for i, f := range defaults {
			if f != nil {
				if row[i], err = f(e); err != nil {
					return fail(err)
				}
			}
		}
		if view {
			if err := x.fireTriggers(t, "INSTEAD OF", "INSERT", or, 0, nil, -1, row, nil); err != nil {
				if errors.Is(err, errIgnoreRow) {
					continue
				}
				return fail(err)
			}
			if err := ret.add(&res, -1, row); err != nil {
				return fail(err)
			}
			continue
		}
		// BEFORE triggers run before the constraints are checked.
		newID := int64(-1) // as in SQLite: unknown before the insert
		if before {
			if err := coerceRow(t, row); err != nil {
				return fail(err)
			}
			if t.RowidCol >= 0 && row[t.RowidCol] != nil {
				newID = row[t.RowidCol].(int64)
			}
			if err := x.fireTriggers(t, "BEFORE", "INSERT", or, 0, nil, newID, row, nil); err != nil {
				if errors.Is(err, errIgnoreRow) {
					continue
				}
				return fail(err)
			}
		}
		if err := x.replaceNulls(t, row, or); err != nil {
			return fail(err)
		}
		if err := prepareRow(t, row); err != nil {
			skip, err := violated(err, or)
			if skip && t.autoIncrement() { // the row uses up its id
				if _, _, err = x.newRowid(t, row); ignorable(err) {
					err = nil
				}
			}
			if err == nil {
				continue
			}
			return fail(err)
		}
		id, free, err := x.newRowid(t, row)
		if err != nil {
			skip, err := violated(err, or)
			if skip {
				continue
			}
			return fail(err)
		}
		self := int64(noRow)
		if free {
			self = id
		}
		if ups != nil || t.mayConflict(or) {
			clashes, err := x.conflicts(t, row, self)
			if err != nil {
				return fail(err)
			}
			// The first clause that names a conflicting key handles the
			// row; without one it is as if there was none.
			var hit *upsert
			var at conflict
			for _, u := range ups {
				for _, c := range clashes {
					if hit == nil && u.matches(c) {
						hit, at = u, c
					}
				}
			}
			if hit != nil {
				if !hit.doNothing {
					if err := x.upsertRow(t, hit, at.rowid, row, ret, &res); err != nil {
						return fail(err)
					}
				}
				continue
			}
			skip, err := x.settle(t, or, clashes)
			if err != nil {
				return fail(err)
			}
			if skip {
				continue
			}
		}
		if id, err = x.insertRow(t, row, id, free); err != nil {
			return fail(err)
		}
		res.RowsAffected++
		res.LastInsertID = id
		x.countRow(id)
		if err := ret.add(&res, id, row); err != nil {
			return fail(err)
		}
		if err := x.afterTriggers(t, "INSERT", or, 0, nil, id, row, nil); err != nil {
			return fail(err)
		}
	}
	if view {
		return res, nil
	}
	return res, x.recordRowids(t)
}

// insertSource computes the rows to insert, of n values each.
func (x *execCtx) insertSource(st *sql.Insert, n int, e *env) ([][]any, error) {
	switch {
	case st.DefaultValues:
		return [][]any{nil}, nil
	case st.Select != nil:
		res, err := x.execSelect(st.Select)
		if err != nil {
			return nil, err
		}
		if len(res.Columns) != n {
			return nil, fmt.Errorf("bangdb: SELECT returns %d columns for %d target columns", len(res.Columns), n)
		}
		return res.Rows, nil
	}
	c := &compiler{x: x, sc: &scope{outer: x.outer}} // outer: NEW/OLD in a trigger
	src := make([][]any, 0, len(st.Rows))
	for _, exprs := range st.Rows {
		if len(exprs) != n {
			return nil, fmt.Errorf("bangdb: %d values for %d columns", len(exprs), n)
		}
		vals := make([]any, len(exprs))
		for j, ex := range exprs {
			f, err := c.compile(ex)
			if err != nil {
				return nil, err
			}
			if vals[j], err = f(e); err != nil {
				return nil, err
			}
		}
		src = append(src, vals)
	}
	return src, nil
}

// upsertRow updates row rowid by the DO UPDATE of u, instead of inserting
// row.
func (x *execCtx) upsertRow(t *Table, u *upsert, rowid int64, row []any, ret *returning, res *Result) error {
	old, _, err := x.getRow(t, rowid)
	if err != nil {
		return err
	}
	n := len(t.Columns) + 1
	copy(u.e.row, old)
	u.e.row[n-1] = rowid
	copy(u.e.row[n:], row)
	u.e.row[2*n-1] = nil
	if u.where != nil {
		v, err := u.where(u.e)
		if err != nil {
			return err
		}
		if ok, _ := value.Truthy(v); !ok {
			return nil
		}
	}
	newRow, set, err := assign(old, u.sets, u.e)
	if err != nil {
		return err
	}
	_, err = x.changeRow(t, "ABORT", rowid, old, newRow, set, func(id int64, row []any) error {
		res.RowsAffected++
		return ret.add(res, id, row)
	})
	return err
}

// assign returns old with the assignments applied, and their columns.
func assign(old []any, sets []colSet, e *env) ([]any, []int, error) {
	row, cols := append([]any(nil), old...), make([]int, len(sets))
	for i, s := range sets {
		v, err := s.fn(e)
		if err != nil {
			return nil, nil, err
		}
		row[s.col], cols[i] = v, s.col
	}
	return row, cols, nil
}

// countRow notes a changed row for changes() and, if it was inserted, for
// last_insert_rowid().
func (x *execCtx) countRow(inserted int64) {
	if x.session != nil {
		x.session.total.Add(1)
		if inserted != noRow {
			x.session.lastID.Store(inserted)
		}
	}
}

// ---- finding the rows to change ----

type target struct {
	rowid int64
	row   []any
	vals  []any // the values of changeQuery.values
}

// collectRowsKept is the number of target rows collect keeps in memory; the
// others keep only their rowid, so that changing millions of rows does not
// hold them all.
const collectRowsKept = 4096

// changeQuery finds the rows that an UPDATE or DELETE changes.
type changeQuery struct {
	t             *Table
	alias         string
	from          []fromItem // the other tables of UPDATE ... FROM
	where         sql.Expr
	order         []sql.OrderItem
	limit, offset sql.Expr
	values        []sql.Expr // evaluated for every row found
}

// collect runs q. All rows are found before any is changed. With other
// tables in the FROM clause, a row is changed once: by the first of them it
// is joined to.
func (x *execCtx) collect(q changeQuery) ([]target, error) {
	items := append([]fromItem{baseItem(q.t, q.alias)}, q.from...)
	sc, levels, final, err := x.buildLevels(items, q.where, nil)
	if err != nil {
		return nil, err
	}
	c := &compiler{x: x, sc: sc}
	values, err := c.compileList(q.values)
	if err != nil {
		return nil, err
	}
	limit, offset, err := x.limits(&sql.Select{Limit: q.limit, Offset: q.offset})
	if err != nil {
		return nil, err
	}
	var order []sortKey
	if limit >= 0 || offset > 0 {
		if order, err = c.compileOrder(q.order); err != nil {
			return nil, err
		}
	}
	x.changing = true
	n := len(q.t.Columns)
	kept := func(i int) bool { return i < collectRowsKept || levels[0].virtual != nil } // rows of a view exist only here
	e := x.newEnv(len(sc.cols))
	var out []target
	var keys [][]any
	seen := map[int64]bool{}
	err = x.runJoin(levels, final, e, func() (bool, error) {
		tg := target{rowid: e.row[n].(int64)}
		if len(items) > 1 {
			if seen[tg.rowid] {
				return true, nil
			}
			seen[tg.rowid] = true
		}
		if kept(len(out)) {
			tg.row = append([]any(nil), e.row[:n]...)
		}
		if len(values) > 0 {
			tg.vals = make([]any, len(values))
			for i, f := range values {
				v, err := f(e)
				if err != nil {
					return false, err
				}
				tg.vals[i] = v
			}
		}
		if len(order) > 0 {
			k, err := orderKeys(order, e)
			if err != nil {
				return false, err
			}
			keys = append(keys, k)
		}
		out = append(out, tg)
		return len(order) > 0 || limit < 0 || int64(len(out))-offset < limit, nil
	})
	if err != nil {
		return nil, err
	}
	if len(order) > 0 {
		perm := make([]int, len(out))
		for i := range perm {
			perm[i] = i
		}
		sortStable(perm, func(a, b int) bool { return compareKeys(order, keys[a], keys[b]) < 0 })
		sorted := make([]target, len(out))
		for i, k := range perm {
			sorted[i] = out[k]
		}
		out = sorted
	}
	out = out[min(offset, int64(len(out))):]
	if limit >= 0 {
		out = out[:min(limit, int64(len(out)))]
	}
	if len(order) == 0 {
		// The order of the changes matters for keys (SET id = id - 1), OR
		// REPLACE and triggers: it must not depend on the index used.
		byID := func(a, b target) int { return cmp.Compare(a.rowid, b.rowid) }
		if !slices.IsSortedFunc(out, byID) {
			slices.SortFunc(out, byID)
		}
	}
	return out, nil
}

// ---- DELETE ----

func (x *execCtx) execDelete(st *sql.Delete) (Result, error) {
	t, view, err := x.dmlTable(st.Schema, st.Table, "DELETE")
	if err != nil {
		return Result{}, err
	}
	q := changeQuery{t: t, alias: st.Alias, where: st.Where, order: st.OrderBy, limit: st.Limit, offset: st.Offset}
	if q.alias == "" {
		q.alias = t.Name
	}
	ret, err := x.compileReturning(t, q.alias, st.Returning)
	if err != nil {
		return Result{}, err
	}
	if ret == nil && st.Alias == "" && st.Limit == nil && !x.hasTriggers(t) {
		if n, done, err := x.deleteByTime(t, st.Where); done || err != nil {
			if x.session != nil {
				x.session.total.Add(n)
			}
			return Result{RowsAffected: n}, err
		}
	}
	targets, err := x.collect(q)
	if err != nil {
		return Result{}, err
	}
	res := ret.result()
	reread := len(t.referencedBy) > 0 || x.hasTriggers(t)
	for _, tg := range targets {
		if view {
			if err := x.fireTriggers(t, "INSTEAD OF", "DELETE", "", tg.rowid, tg.row, 0, nil, nil); err != nil {
				if errors.Is(err, errIgnoreRow) {
					continue
				}
				return Result{}, err
			}
			if err := ret.add(&res, tg.rowid, tg.row); err != nil {
				return Result{}, err
			}
			continue
		}
		if tg.row == nil || reread {
			// Foreign key actions or triggers may have removed or changed it.
			row, ok, err := x.getRow(t, tg.rowid)
			if err != nil {
				return Result{}, err
			}
			if !ok {
				continue
			}
			tg.row = row
		}
		err := x.eraseRow(t, "", tg.rowid, tg.row, func(row []any) error {
			res.RowsAffected++
			return ret.add(&res, tg.rowid, row)
		})
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

// eraseRow deletes a row for a statement or a foreign key action: with the
// table's triggers, whose conflict handling is or. deleted, if not nil, is called once the row is gone,
// before the AFTER triggers; it is not called if a trigger skips the row.
func (x *execCtx) eraseRow(t *Table, or string, rowid int64, row []any, deleted func(row []any) error) error {
	cur := row
	if x.hasTriggers(t) {
		if err := x.fireTriggers(t, "BEFORE", "DELETE", or, rowid, row, 0, nil, nil); err != nil {
			if errors.Is(err, errIgnoreRow) {
				return nil
			}
			return err
		}
		// The trigger may have deleted the row, or changed it: OLD and
		// RETURNING still give the values before.
		var ok bool
		var err error
		if cur, ok, err = x.getRow(t, rowid); err != nil || !ok {
			return err
		}
	}
	if err := x.removeRow(t, rowid, cur); err != nil {
		return err
	}
	x.countRow(noRow)
	if deleted != nil {
		if err := deleted(row); err != nil {
			return err
		}
	}
	return x.afterTriggers(t, "DELETE", or, rowid, row, 0, nil, nil)
}

// ---- UPDATE ----

func (x *execCtx) execUpdate(st *sql.Update) (Result, error) {
	or := cmp.Or(x.or, st.Or)
	t, view, err := x.dmlTable(st.Schema, st.Table, "UPDATE")
	if err != nil {
		return Result{}, err
	}
	q := changeQuery{t: t, alias: st.Alias, where: st.Where, order: st.OrderBy, limit: st.Limit, offset: st.Offset}
	if q.alias == "" {
		q.alias = t.Name
	}
	ret, err := x.compileReturning(t, q.alias, st.Returning)
	if err != nil {
		return Result{}, err
	}
	sets := make([]colSet, len(st.Sets))
	for i, a := range st.Sets {
		if sets[i].col, err = t.assignable(a.Column, "UPDATE"); err != nil {
			return Result{}, err
		}
	}
	e := x.newEnv(len(t.Columns) + 1)
	if st.From != nil {
		// The new values use the joined tables: they are computed while the
		// rows are searched.
		q.from = fromItems(st.From, st.Joins)
		for _, item := range q.from {
			if item.right { // must not keep rows the updated table lacks
				nest := &sql.Select{Items: []sql.SelectItem{{Star: true}}, From: st.From, Joins: st.Joins}
				q.from = []fromItem{{ref: sql.TableRef{Nest: true, Sub: nest}}}
				break
			}
		}
		for _, a := range st.Sets {
			q.values = append(q.values, a.Value)
		}
	} else {
		c := &compiler{x: x, sc: &scope{cols: tableScope(t, q.alias, 0, false), outer: x.outer}}
		for i, a := range st.Sets {
			if sets[i].fn, err = c.compile(a.Value); err != nil {
				return Result{}, err
			}
		}
	}
	targets, err := x.collect(q)
	if err != nil {
		return Result{}, err
	}
	res := ret.result()
	reread := len(t.referencedBy) > 0 || x.hasTriggers(t) || t.replaces(or)
	for _, tg := range targets {
		if tg.row == nil || reread && !view {
			row, ok, err := x.getRow(t, tg.rowid)
			if err != nil {
				return Result{}, err
			}
			if !ok {
				continue
			}
			tg.row = row
		}
		if st.From != nil {
			for i := range sets {
				v := tg.vals[i]
				sets[i].fn = func(*env) (any, error) { return v, nil }
			}
		}
		copy(e.row, tg.row)
		e.row[len(t.Columns)] = tg.rowid
		newRow, set, err := assign(tg.row, sets, e)
		if err != nil {
			return Result{}, err
		}
		if view {
			if err := x.fireTriggers(t, "INSTEAD OF", "UPDATE", or, tg.rowid, tg.row, tg.rowid, newRow, set); err != nil {
				if errors.Is(err, errIgnoreRow) {
					continue
				}
				return Result{}, err
			}
			if err := ret.add(&res, tg.rowid, newRow); err != nil {
				return Result{}, err
			}
			continue
		}
		_, err = x.changeRow(t, or, tg.rowid, tg.row, newRow, set, func(id int64, row []any) error {
			res.RowsAffected++
			return ret.add(&res, id, row)
		})
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

// changeRow updates a row for a statement or a foreign key action: with the
// table's triggers, and or for conflicts ("" for the constraints' own
// clauses, which such actions and UPSERT do not follow). set lists
// the columns assigned. changed, if not nil, is called with the row's new id
// before the AFTER triggers. The result is false if the row was skipped.
func (x *execCtx) changeRow(t *Table, or string, rowid int64, old, newRow []any, set []int, changed func(id int64, row []any) error) (bool, error) {
	before := old // for the triggers, even if they change the row themselves
	if x.hasTriggers(t) {
		// The triggers see the values as they will be stored.
		if err := coerceRow(t, newRow); err != nil {
			return false, err
		}
		newID := rowid
		if t.RowidCol >= 0 && newRow[t.RowidCol] != nil {
			newID = newRow[t.RowidCol].(int64)
		}
		if err := x.fireTriggers(t, "BEFORE", "UPDATE", or, rowid, old, newID, newRow, set); err != nil {
			if errors.Is(err, errIgnoreRow) {
				err = nil
			}
			return false, err
		}
		// The trigger may have changed the row itself: only the assigned
		// columns replace what is there now.
		cur, ok, err := x.getRow(t, rowid)
		if err != nil || !ok {
			return false, err
		}
		row := append([]any(nil), cur...)
		for _, c := range set {
			row[c] = newRow[c]
		}
		old, newRow = cur, row
	}
	if t.RowidCol >= 0 && newRow[t.RowidCol] == nil {
		// not a constraint that OR IGNORE skips, as in SQLite
		return false, fmt.Errorf("bangdb: column %s.%s: type mismatch: a row id cannot be NULL", t.Name, t.Columns[t.RowidCol].Name)
	}
	if err := x.replaceNulls(t, newRow, or); err != nil {
		return false, err
	}
	err := prepareRow(t, newRow)
	if err == nil && t.mayConflict(or) {
		clashes, err := x.conflicts(t, newRow, rowid)
		if err != nil {
			return false, err
		}
		if skip, err := x.settle(t, or, clashes); skip || err != nil {
			return false, err
		}
		// Foreign key actions may have changed the row.
		cur, ok, err := x.getRow(t, rowid)
		if err != nil || !ok {
			return false, err
		}
		old = cur
	}
	id := rowid
	if err == nil {
		id, err = x.checkUpdate(t, rowid, old, newRow)
	}
	if err != nil {
		_, err = violated(err, or)
		return false, err
	}
	if err := x.applyUpdate(t, rowid, old, id, newRow); err != nil {
		return false, err
	}
	x.countRow(noRow)
	if changed != nil {
		if err := changed(id, newRow); err != nil {
			return false, err
		}
	}
	return true, x.afterTriggers(t, "UPDATE", or, rowid, before, id, newRow, set)
}

// checkUpdate checks the keys of newRow (already prepared), which is to
// replace row oldID with content old, and returns the row's new id.
func (x *execCtx) checkUpdate(t *Table, oldID int64, old, newRow []any) (int64, error) {
	newID := oldID
	if t.RowidCol >= 0 {
		newID = newRow[t.RowidCol].(int64)
	}
	if tc := t.timeColumn(); tc >= 0 && !bytes.Equal(value.AppendKey(nil, old[tc]), value.AppendKey(nil, newRow[tc])) {
		// The row's time is its position: it moves.
		var err error
		if newID, err = x.rows(t).(store.RowidAssigner).AssignRowid(newRow); err != nil {
			return 0, err
		}
	}
	if newID != oldID {
		if _, exists, err := x.getRow(t, newID); err != nil {
			return 0, err
		} else if exists {
			return 0, t.rowidViolated()
		}
	}
	for _, ix := range t.uniques {
		if ix.pred == nil && bytes.Equal(ix.fullKey(old), ix.fullKey(newRow)) {
			continue
		}
		if err := x.checkUnique(t, ix, newRow, oldID); err != nil {
			return 0, err
		}
	}
	return newID, nil
}

// applyUpdate replaces row oldID by newRow as row newID, maintains the
// indexes and applies foreign keys.
func (x *execCtx) applyUpdate(t *Table, oldID int64, old []any, newID int64, newRow []any) error {
	if err := x.checkParents(t, newID, newRow, old); err != nil {
		return err
	}
	for _, ix := range t.indexes {
		before, err := indexEntry(ix, old, oldID)
		if err != nil {
			return err
		}
		after, err := indexEntry(ix, newRow, newID)
		if err != nil {
			return err
		}
		if bytes.Equal(before, after) {
			continue
		}
		if before != nil {
			if _, err := x.index(ix).Delete(before); err != nil {
				return err
			}
		}
		if after != nil {
			if err := x.index(ix).Put(after); err != nil {
				return err
			}
		}
	}
	rows := x.rows(t)
	if newID != oldID {
		if _, err := rows.Delete(oldID); err != nil {
			return err
		}
		x.freeRowid(t, oldID)
	}
	if err := rows.Put(newID, newRow); err != nil {
		return err
	}
	if err := x.v.SpillPoint(); err != nil {
		return err
	}
	x.closureUpdated(t, old, newRow)
	x.noteRowid(t, newID)
	if err := x.recordSequence(t, newID); err != nil {
		return err
	}
	return x.parentUpdated(t, old, newRow)
}

// writeRow stores a row and its index entries without constraint checks.
func (x *execCtx) writeRow(t *Table, rowid int64, row []any) error {
	for _, ix := range t.indexes {
		k, err := indexEntry(ix, row, rowid)
		if err != nil {
			return err
		}
		if k == nil {
			continue
		}
		if err := x.index(ix).Put(k); err != nil {
			return err
		}
	}
	if err := x.rows(t).Put(rowid, row); err != nil {
		return err
	}
	return x.v.SpillPoint()
}
