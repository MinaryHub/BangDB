package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/value"
)

// This file resolves FROM clauses: which tables they name, what their
// columns are called, and which conditions belong to which table.
//
// Outer joins run on the same nested loops as inner ones. A LEFT JOIN level
// without a match continues once with NULLs. For RIGHT and FULL JOIN the
// rows of the right table that matched are remembered; when the loops are
// done, the others are visited with NULLs in the tables before them
// (joiner.unmatched). Conditions of the WHERE clause on those tables must
// see such rows too, so they are checked last.

// fromItem is one table of a FROM clause and how it is joined to those
// before it.
type fromItem struct {
	ref         sql.TableRef
	left, right bool // rows without a match are kept: LEFT, RIGHT or (both) FULL JOIN
	on          sql.Expr
	using       []string
	natural     bool
}

func fromItems(from *sql.TableRef, joins []sql.Join) []fromItem {
	if from == nil {
		return nil
	}
	items := []fromItem{{ref: *from}}
	for _, j := range joins {
		items = append(items, fromItem{ref: j.Table, left: j.Left, right: j.Right, on: j.On, using: j.Using, natural: j.Natural})
	}
	return items
}

// baseItem is the FROM clause of a statement on one table.
func baseItem(t *Table, alias string) fromItem {
	return fromItem{ref: sql.TableRef{Schema: t.schemaName(), Name: t.Name, Alias: alias, Base: true}}
}

// errOuterRow is returned by references to an enclosing query's row while
// there is none: the derived table read then depends on that row.
var errOuterRow = errors.New("bangdb: internal error: no row of the enclosing query")

// dependsOn runs fn without a current row of the enclosing query o and
// reports whether fn used it (its result is then meaningless).
func dependsOn(o *outerCtx, fn func() error) (bool, error) {
	if o == nil {
		return false, fn()
	}
	used, cur := o.used, o.cur
	o.used, o.cur = false, nil
	err := fn()
	dep := o.used
	o.used, o.cur = used || dep, cur
	if dep {
		err = nil
	}
	return dep, err
}

// source is a table of a FROM clause.
type source struct {
	t     *Table
	alias string
	// virtual holds the rows of a derived table; lazy computes them for each
	// row of the enclosing query they depend on.
	virtual [][]any
	lazy    func() ([][]any, error)
	fn      *tableFunc
	lateral *subplan
	rec     *cteDef // the recursive WITH table being computed that it reads
	pushed  []derivedFilter
	nested  *scope // columns of a parenthesised join
}

// virtualTable describes computed rows as a table. Columns with the name of
// an earlier one are called name:1, name:2, ... as in SQLite.
func virtualTable(name string, cols []string, types []value.Type, colls []string) *Table {
	t := &Table{Name: name, RowidCol: -1}
	seen := make(map[string]bool, len(cols))
	for i, c := range cols {
		unique := c
		for n := 1; seen[strings.ToLower(unique)]; n++ {
			unique = fmt.Sprintf("%s:%d", c, n)
		}
		seen[strings.ToLower(unique)] = true
		col := Column{Name: unique, Type: value.Any}
		if i < len(types) {
			col.outType = types[i]
		}
		if i < len(colls) {
			col.Collate = colls[i]
		}
		t.Columns = append(t.Columns, col)
	}
	return t
}

func notNil(rows [][]any) [][]any {
	if rows == nil {
		return [][]any{}
	}
	return rows
}

// source finds the table that items[i] names, computing derived tables. sc
// has the columns of the tables before it.
func (x *execCtx) source(sc *scope, items []fromItem, i int, where sql.Expr) (source, error) {
	ref := items[i].ref
	s := source{alias: ref.Alias}
	if s.alias == "" {
		s.alias = ref.Name
	}
	filters := func() []derivedFilter { return x.derivedFilters(items, i, where, s.alias) }
	if ref.Lateral {
		sp, err := (&compiler{x: x, sc: sc}).subplan(ref.Sub)
		if err != nil {
			return s, err
		}
		if sp.level >= 0 { // otherwise it is like any derived table
			p := sp.run.p
			s.lateral, s.t, s.virtual = sp, virtualTable(s.alias, p.cols, p.outTypes, p.colls), [][]any{}
			return s, nil
		}
	}
	switch {
	case ref.Func:
		fn, err := x.tableFunc(ref.Name, len(ref.Args))
		if err != nil {
			return s, err
		}
		s.fn, s.t, s.virtual = fn, fn.table(ref.Name), [][]any{}
	case ref.Nest:
		return x.nestedJoin(ref.Sub)
	case ref.Sub != nil:
		y := *x // for rows computed later
		var res Result
		dep, err := dependsOn(x.outer, func() (err error) {
			res, s.pushed, err = x.execPushed(ref.Sub, nil, filters())
			return err
		})
		if err != nil {
			return s, err
		}
		if dep {
			run, err := y.prepareSelect(ref.Sub)
			if err != nil {
				return s, err
			}
			res, s.pushed = Result{Columns: run.p.cols, outTypes: run.p.outTypes, colls: run.p.colls}, nil
			s.lazy = func() ([][]any, error) { return y.rowsOf(run) }
		}
		s.t, s.virtual = virtualTable(s.alias, res.Columns, res.outTypes, res.colls), notNil(res.Rows)
	default:
		if def := x.cte(ref.Name); def != nil && !ref.Base && ref.Schema == "" {
			return x.cteSource(def, s.alias, filters)
		}
		if t := x.cat.findTable(ref.Schema, ref.Name); t != nil {
			s.t = t
			return s, nil
		}
		if v := x.cat.findView(ref.Schema, ref.Name); v != nil {
			var err error
			s.t, s.virtual, s.pushed, err = x.viewTable(v, s.alias, filters()...)
			return s, err
		}
		if fn := x.systemTable(ref.Schema, ref.Name); fn != nil && !ref.Base {
			s.fn, s.t, s.virtual = fn, fn.table(ref.Name), [][]any{}
			return s, nil
		}
		var err error
		s.t, err = x.table(ref.Schema, ref.Name)
		return s, err
	}
	return s, nil
}

// rowsOf runs a planned SELECT and returns its rows.
func (x *execCtx) rowsOf(run *selectRun) ([][]any, error) {
	rows := [][]any{}
	err := x.runSelect(run, func(vals []any) (bool, error) {
		rows = append(rows, vals)
		return true, nil
	})
	return rows, err
}

// nestedJoin computes a parenthesised join, as in a LEFT JOIN (b JOIN c ON
// ...) ON .... Its columns keep the names of their tables.
func (x *execCtx) nestedJoin(sel *sql.Select) (source, error) {
	var s source
	var sc *scope
	var levels []*level
	var final []evalFn
	var planErr error
	y := *x // for rows computed later
	rows := func() ([][]any, error) {
		out := [][]any{}
		e := y.newEnv(len(sc.cols))
		err := y.runJoin(levels, final, e, func() (bool, error) {
			out = append(out, append([]any(nil), e.row...))
			return true, nil
		})
		return out, err
	}
	dep, err := dependsOn(x.outer, func() (err error) {
		if sc, levels, final, planErr = x.buildLevels(fromItems(sel.From, sel.Joins), nil, nil); planErr != nil {
			return planErr
		}
		s.virtual, err = rows()
		return err
	})
	if planErr != nil {
		return s, planErr
	}
	if err != nil {
		return s, err
	}
	if dep {
		s.virtual, s.lazy = [][]any{}, rows
	}
	s.nested = sc
	s.t = &Table{RowidCol: -1}
	for i, c := range sc.cols {
		s.t.Columns = append(s.t.Columns, Column{Name: columnTitle(levels, sc, i), Type: value.Any, Collate: c.coll, outType: c.typ})
	}
	return s, nil
}

// columnTitle returns column i of a scope as its table spells it.
func columnTitle(levels []*level, sc *scope, i int) string {
	c := sc.cols[i]
	l := levels[c.level]
	if pos := i - l.offset; pos < len(l.t.Columns) {
		return l.t.Columns[pos].Name
	}
	return c.name
}

// buildLevels resolves the FROM clause into a scope and per-table levels,
// pushes WHERE conjuncts down to the earliest level where they can be
// evaluated and chooses an access path per level. Remaining conditions are
// returned as the final filter. aliases are the names of a SELECT list that
// WHERE may use for lack of a column of that name.
func (x *execCtx) buildLevels(items []fromItem, where sql.Expr, aliases map[string]sql.Expr) (*scope, []*level, []evalFn, error) {
	fail := func(err error) (*scope, []*level, []evalFn, error) { return nil, nil, nil, err }
	sc := &scope{outer: x.outer}
	var levels []*level
	seen := map[string]bool{}
	lastRight := -1
	for i, item := range items {
		s, err := x.source(sc, items, i, where)
		if err != nil {
			return fail(err)
		}
		l := &level{t: s.t, alias: s.alias, offset: len(sc.cols), left: item.left, right: item.right,
			virtual: s.virtual, lazy: s.lazy, fn: s.fn, lateral: s.lateral, pushed: pushedDesc(s.pushed), hint: item.ref.Index, noIndex: item.ref.NotIndexed}
		if item.right {
			lastRight = i
		}
		names := []string{strings.ToLower(s.alias)}
		if s.nested != nil {
			names = nil
			for j, c := range s.nested.cols {
				if j == 0 || c.level != s.nested.cols[j-1].level {
					names = append(names, c.table)
				}
			}
		}
		for _, n := range names {
			if seen[n] {
				return fail(fmt.Errorf("bangdb: ambiguous table name %s (use an alias)", n))
			}
			seen[n] = true
		}
		if s.rec != nil {
			s.rec.levels = append(s.rec.levels, l)
		}
		if len(item.ref.Columns) > 0 {
			if s.nested != nil || len(item.ref.Columns) != len(l.t.Columns) {
				return fail(fmt.Errorf("bangdb: table %s has %d columns but %d names are given", l.alias, len(l.t.Columns), len(item.ref.Columns)))
			}
			t := *l.t
			t.Columns = append([]Column(nil), t.Columns...)
			for k, n := range item.ref.Columns {
				t.Columns[k].Name = n
			}
			l.t = &t
		}
		if s.nested != nil {
			for _, c := range s.nested.cols {
				c.level = i
				sc.cols = append(sc.cols, c)
			}
			for name, slots := range s.nested.merged {
				moved := make([]int, len(slots))
				for k, slot := range slots {
					moved[k] = slot + l.offset
				}
				sc.merge(name, moved)
			}
			sc.cols = append(sc.cols, scopeCol{level: i, hidden: true}) // no rowid of its own
		} else {
			sc.cols = append(sc.cols, tableScope(l.t, l.alias, i, false)...)
		}
		levels = append(levels, l)
		if item.natural || item.using != nil {
			on, err := x.joinColumns(sc, levels, item)
			if err != nil {
				return fail(err)
			}
			items[i].on = and(item.on, on)
		}
	}
	c := &compiler{x: x, sc: sc, aliases: aliases}
	for i, l := range levels {
		if l.lateral != nil && i <= lastRight {
			return fail(fmt.Errorf("bangdb: the LATERAL subquery %s cannot be used with a RIGHT or FULL JOIN after it", l.alias))
		}
		if l.fn == nil {
			continue
		}
		// The arguments are evaluated for each row of the tables before.
		for _, a := range items[i].ref.Args {
			var f evalFn
			lvl, err := sc.levelUsed(func() (err error) {
				f, err = c.compile(a)
				return err
			})
			if err != nil {
				return fail(err)
			}
			if lvl >= i || lvl >= 0 && i <= lastRight {
				return fail(fmt.Errorf("bangdb: the arguments of %s() may only use tables to its left", l.fn.name))
			}
			l.fnArgs = append(l.fnArgs, f)
		}
	}
	where = expandAliases(where, sc, aliases)
	if order := x.reorderJoin(sc, levels, items, where, c); order != nil {
		// Inner joins only: ON conditions are WHERE conditions, placed by
		// the tables they use.
		pos := make([]int, len(order))
		reordered := make([]*level, len(order))
		for k, li := range order {
			pos[li] = k
			reordered[k] = levels[li]
		}
		for i := range sc.cols {
			sc.cols[i].level = pos[sc.cols[i].level]
		}
		levels = reordered
		for i := range items {
			where = and(where, items[i].on)
			items[i].on = nil
		}
	}
	accessConds := make([][]sql.Expr, len(levels))
	// compile returns the level where the condition cj can be checked.
	compile := func(cj sql.Expr) (f evalFn, lvl int, err error) {
		lvl, err = sc.levelUsed(func() error {
			f, err = c.compile(cj)
			return err
		})
		return f, lvl, err
	}
	// Conditions with subqueries are checked after the others of a level.
	subFilters := make([][]evalFn, len(levels))
	addFilter := func(lvl int, cj sql.Expr, f evalFn) {
		if containsSubquery(cj) {
			subFilters[lvl] = append(subFilters[lvl], f)
			if !x.lookupIn(c, cj, lvl) {
				return
			}
		} else {
			levels[lvl].filters = append(levels[lvl].filters, f)
		}
		accessConds[lvl] = append(accessConds[lvl], cj)
	}
	var final []evalFn
	// ON conditions belong to their join level.
	for i, item := range items {
		for _, cj := range conjuncts(item.on) {
			f, lvl, err := compile(cj)
			if err != nil {
				return fail(err)
			}
			if lvl > i {
				return fail(errors.New("bangdb: an ON clause refers to a table to its right"))
			}
			addFilter(i, cj, f)
		}
	}
	for _, cj := range conjuncts(where) {
		if c.hasOwnAggregate(cj) {
			return fail(fmt.Errorf("bangdb: misuse of aggregate function in WHERE"))
		}
		f, lvl, err := compile(cj)
		if err != nil {
			return fail(err)
		}
		lvl = max(lvl, 0)
		// A WHERE condition on an outer-joined table must see the
		// NULL-extended row, so it is evaluated after the join. Without
		// any table (SELECT ... WHERE ...) everything is a final filter.
		if len(levels) == 0 || levels[lvl].left || lvl <= lastRight {
			final = append(final, f)
			continue
		}
		addFilter(lvl, cj, f)
	}
	for i, l := range levels {
		l.filters = append(l.filters, subFilters[i]...)
	}
	for i, l := range levels {
		if l.hint != "" || l.noIndex {
			if l.virtual != nil {
				return fail(fmt.Errorf("bangdb: INDEXED BY needs a table, %s is not one", l.alias))
			}
			if l.hint != "" && !slices.ContainsFunc(l.t.indexes, func(ix *Index) bool { return strings.EqualFold(ix.Name, l.hint) }) {
				return fail(fmt.Errorf("bangdb: no such index: %s", l.hint))
			}
		}
		if l.fn != nil {
			l.acc = &access{kind: accFull, desc: "SCAN FUNCTION " + l.fn.name}
			continue
		}
		if l.virtual != nil {
			l.acc = &access{kind: accFull, desc: "SCAN SUBQUERY " + l.alias + l.pushed}
			if l.lateral != nil {
				l.acc.desc = "SCAN LATERAL SUBQUERY " + l.alias
				continue
			}
			if a, err := hashAccess(sc, l, i, accessConds[i], c); err != nil {
				return fail(err)
			} else if a != nil {
				a.desc = fmt.Sprintf("SCAN SUBQUERY %s USING HASH%s", l.alias, strings.TrimPrefix(a.desc, "SCAN "+l.t.Name+" USING HASH")) + l.pushed
				l.acc = a
			}
			continue
		}
		acc, err := chooseAccess(sc, l, i, accessConds[i], c)
		if err == nil && l.hint != "" && acc.kind != accIndex {
			acc, err = scanHinted(sc, l, i, accessConds[i])
		}
		if err != nil {
			return fail(err)
		}
		l.acc = acc
	}
	return sc, levels, final, nil
}

// scanHinted is the access path for INDEXED BY an index that the conditions
// cannot be looked up in: all of its entries.
func scanHinted(sc *scope, l *level, li int, conds []sql.Expr) (*access, error) {
	for _, ix := range l.indexes() {
		if ix.Where == "" || impliesIndexWhere(ix, conds, sc, l, li) {
			return &access{kind: accIndex, ix: ix, desc: fmt.Sprintf("SCAN %s USING INDEX %s", l.t.Name, ix.Name)}, nil
		}
	}
	return nil, fmt.Errorf("bangdb: index %s cannot be used for this query", l.hint)
}

func and(a, b sql.Expr) sql.Expr {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	return &sql.Binary{Op: "AND", L: a, R: b}
}

// joinColumns turns the USING clause (or NATURAL) of the last level into a
// condition. The column of the right table is then only visible with the
// table's name. After a RIGHT or FULL JOIN the plain name stands for the
// first of the columns that is not NULL.
func (x *execCtx) joinColumns(sc *scope, levels []*level, item fromItem) (sql.Expr, error) {
	li := len(levels) - 1
	l := levels[li]
	find := func(name string, right bool) (int, error) {
		found := -1
		for i, c := range sc.cols {
			if c.hidden || c.merged || c.name != name || (c.level == li) != right {
				continue
			}
			if found >= 0 {
				return -1, fmt.Errorf("bangdb: ambiguous column name %q in a USING clause or NATURAL JOIN", name)
			}
			found = i
		}
		return found, nil
	}
	names := item.using
	if item.natural {
		names = nil
		for i, c := range sc.cols[l.offset:] {
			if c.hidden || c.merged {
				continue
			}
			if j, err := find(c.name, false); err != nil {
				return nil, err
			} else if j >= 0 {
				names = append(names, columnTitle(levels, sc, l.offset+i))
			}
		}
	}
	var on sql.Expr
	for _, name := range names {
		key := strings.ToLower(name)
		a, err := find(key, false)
		if err != nil {
			return nil, err
		}
		b, err := find(key, true)
		if err != nil {
			return nil, err
		}
		if a < 0 || b < 0 {
			return nil, fmt.Errorf("bangdb: cannot join using column %s - it is not in both tables", name)
		}
		left := []int{a}
		if slots := sc.merged[key]; slots != nil {
			left = slots
		}
		on = and(on, &sql.Binary{Op: "=", L: slotRef(left...), R: slotRef(b)})
		sc.cols[b].merged = true
		if item.right {
			sc.merge(key, append(append([]int(nil), left...), b))
		}
	}
	return on, nil
}

// expandAliases replaces the names in e that no table has a column for by
// the SELECT items they are aliases of.
func expandAliases(e sql.Expr, sc *scope, aliases map[string]sql.Expr) sql.Expr {
	if len(aliases) == 0 || e == nil {
		return e
	}
	return sql.Rewrite(e, func(n sql.Expr) sql.Expr {
		if r, ok := n.(*sql.ColumnRef); ok && r.Table == "" {
			if item := aliases[strings.ToLower(r.Name)]; item != nil {
				if _, err := sc.resolve("", r.Name); err != nil {
					return item
				}
			}
		}
		return n
	})
}

// ---- running joins ----

// runJoin enumerates all combined rows of levels (nested loop join) and calls
// emit for each one passing all filters. emit returns false to stop.
func (x *execCtx) runJoin(levels []*level, final []evalFn, e *env, emit func() (bool, error)) error {
	j := joiner{x: x, levels: levels, final: final, e: e, emit: emit}
	for i, l := range levels {
		if l.lazy != nil {
			rows, err := l.lazy()
			if err != nil {
				return err
			}
			l.virtual = rows
			if l.acc.kind == accHash {
				l.acc.hash = nil
			}
		}
		if l.right {
			if j.matched == nil {
				j.matched = make([]map[int64]bool, len(levels))
			}
			j.matched[i] = map[int64]bool{}
		}
	}
	if err := j.run(0); err != nil || j.matched == nil {
		return err
	}
	for i, l := range levels {
		if l.right && !j.stopped {
			if err := j.unmatched(i); err != nil {
				return err
			}
		}
	}
	return nil
}

type joiner struct {
	x       *execCtx
	levels  []*level
	final   []evalFn
	e       *env
	emit    func() (bool, error)
	stopped bool
	matched []map[int64]bool // per RIGHT / FULL JOIN level: the rows that found a partner
}

func (j *joiner) run(li int) error {
	e := j.e
	if li == len(j.levels) {
		ok, err := passes(j.final, e)
		if err != nil || !ok {
			return err
		}
		cont, err := j.emit()
		if !cont {
			j.stopped = true
		}
		return err
	}
	l := j.levels[li]
	matched := false
	st := l.stats
	if st != nil {
		st.loops++
	}
	err := j.x.scanLevel(l, e, func(rowid int64, row []any) (bool, error) {
		copy(e.row[l.offset:], row)
		e.row[l.rowidSlot()] = rowid
		if st != nil {
			st.scanned++
		}
		ok, err := passes(l.filters, e)
		if err != nil || !ok {
			return err == nil, err
		}
		if st != nil {
			st.rows++
		}
		matched = true
		if l.right {
			j.matched[li][rowid] = true
		}
		if err := j.run(li + 1); err != nil {
			return false, err
		}
		return !j.stopped, nil
	})
	if err != nil || j.stopped {
		return err
	}
	if !matched && l.left {
		if st != nil {
			st.rows++
		}
		j.clear(li)
		return j.run(li + 1)
	}
	return nil
}

// clear sets the columns of level li to NULL.
func (j *joiner) clear(li int) {
	l := j.levels[li]
	for i := l.offset; i <= l.rowidSlot(); i++ {
		j.e.row[i] = nil
	}
}

// unmatched continues with the rows of level li that no row of the tables
// before it was joined to.
func (j *joiner) unmatched(li int) error {
	for i := 0; i < li; i++ {
		j.clear(i)
	}
	e, l := j.e, *j.levels[li]
	l.acc = &access{kind: accFull, cols: l.acc.cols}
	return j.x.scanLevel(&l, e, func(rowid int64, row []any) (bool, error) {
		if j.matched[li][rowid] {
			return true, nil
		}
		copy(e.row[l.offset:], row)
		e.row[l.rowidSlot()] = rowid
		if l.stats != nil {
			l.stats.rows++
		}
		err := j.run(li + 1)
		return err == nil && !j.stopped, err
	})
}
