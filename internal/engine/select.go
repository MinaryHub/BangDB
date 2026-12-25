package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/value"
)

type outRow struct {
	vals []any
	keys []any
}

// selectPlan is a compiled SELECT.
type selectPlan struct {
	sc     *scope
	levels []*level
	final  []evalFn
	cols   []string
	types  []string
	items  []evalFn
	exprs  []sql.Expr // output expressions (with * expanded)
	// outTypes and colls give the type and collation that comparisons with
	// the output columns use.
	outTypes []value.Type
	colls    []string
	orderBy  []orderFn
	agg      bool
	aggs     []*aggSpec
	bare     int // the MIN or MAX whose row gives the columns outside of aggregates, or -1
	wins     []*winSpec
	groupBy  []evalFn
	groups   *grouping // set if there are several groupings
	having   evalFn
	ordered  bool // the scan already delivers rows in ORDER BY order
}

type orderFn struct {
	sortKey
	outIdx int    // >= 0: sort by output column
	coll   string // collation applied to that column
}

func (x *execCtx) planSelect(st *sql.Select) (*selectPlan, error) {
	p := &selectPlan{bare: -1}
	aliases := map[string]sql.Expr{}
	for _, it := range st.Items {
		if it.Alias != "" && !x.hasAggregate(it.Expr) && !hasWindow(it.Expr) {
			if _, dup := aliases[strings.ToLower(it.Alias)]; !dup {
				aliases[strings.ToLower(it.Alias)] = it.Expr
			}
		}
	}
	var err error
	keep, cur := x.keepJoinOrder, x.curSelect
	x.keepJoinOrder = len(st.OrderBy) > 0 && st.Limit != nil
	x.curSelect = st
	p.sc, p.levels, p.final, err = x.buildLevels(fromItems(st.From, st.Joins), st.Where, aliases)
	x.keepJoinOrder, x.curSelect = keep, cur
	if err != nil {
		return nil, err
	}

	p.agg = len(st.GroupBy) > 0 || st.GroupSets != nil || st.Having != nil
	c := &compiler{x: x, sc: p.sc, aggs: &p.aggs, wins: &p.wins}

	// Projection.
	var exprs []sql.Expr
	for _, it := range st.Items {
		if it.Star {
			if st.From == nil {
				return nil, errors.New("bangdb: no tables specified for *")
			}
			matched := false
			for i, col := range p.sc.cols {
				if col.hidden || it.StarTable != "" && col.table != strings.ToLower(it.StarTable) || it.StarTable == "" && col.merged {
					continue
				}
				matched = true
				ref := &sql.ColumnRef{Table: col.table, Name: col.name}
				if it.StarTable == "" && p.sc.merged[col.name] != nil {
					ref.Table = "" // the first of the joined columns that is not NULL
				}
				exprs = append(exprs, ref)
				p.cols = append(p.cols, columnTitle(p.levels, p.sc, i))
			}
			if !matched {
				return nil, fmt.Errorf("bangdb: no such table: %s", it.StarTable)
			}
			continue
		}
		exprs = append(exprs, it.Expr)
		p.cols = append(p.cols, outputName(it))
	}
	p.exprs = exprs
	for _, e := range exprs {
		p.types = append(p.types, p.declType(e))
		p.outTypes = append(p.outTypes, c.typeOf(e))
		p.colls = append(p.colls, c.collationOf(e))
	}
	aliases = map[string]sql.Expr{}
	for _, it := range st.Items {
		if it.Alias != "" {
			aliases[strings.ToLower(it.Alias)] = it.Expr
		}
	}
	if p.agg {
		if err := x.planGroupBy(p, c, st, aliases); err != nil {
			return nil, err
		}
	}
	for _, e := range exprs {
		f, err := c.compile(e)
		if err != nil {
			return nil, err
		}
		p.items = append(p.items, f)
	}

	c.aliases = aliases
	// ORDER BY: output ordinal, output alias, or an expression.
	for _, o := range st.OrderBy {
		of := orderFn{outIdx: -1}
		if of.outIdx, err = ordinal(o.Expr, len(p.items), "ORDER BY"); err != nil {
			return nil, err
		}
		if cr, ok := o.Expr.(*sql.ColumnRef); ok && cr.Table == "" {
			k := 0 // position among the expanded items
			for _, it := range st.Items {
				if it.Star {
					k += len(exprs) - len(st.Items) + 1
					if countStars(st.Items) > 1 {
						break // compiled as an expression below
					}
					continue
				}
				if it.Alias != "" && strings.EqualFold(it.Alias, cr.Name) {
					of.outIdx = k
					break
				}
				k++
			}
		}
		if of.outIdx >= 0 {
			of.coll = p.colls[of.outIdx]
			of.sortKey = newSortKey(o, nil)
		} else {
			f, err := c.compile(o.Expr)
			if err != nil {
				return nil, err
			}
			of.sortKey = newSortKey(o, withCollation(f, c.collationOf(o.Expr)))
		}
		p.orderBy = append(p.orderBy, of)
	}

	p.agg = p.agg || len(p.aggs) > 0
	if !p.agg && !st.Distinct && len(st.OrderBy) > 0 && len(p.levels) > 0 && len(p.wins) == 0 {
		p.ordered = p.useScanOrder(st)
	}
	defer p.coveringIndexes() // once every expression is compiled
	if p.agg {
		if st.Having != nil {
			hc := *c
			hc.wins = nil
			if p.having, err = hc.compile(st.Having); err != nil {
				return nil, err
			}
		}
		for i, a := range p.aggs {
			if (a.name == "MIN" || a.name == "MAX") && len(a.order) == 0 {
				p.bare = i
				break
			}
		}
	}
	return p, nil
}

// planGroupBy plans the GROUP BY clause of st. Its terms may be columns,
// aliases, ordinals of the result or other expressions.
func (x *execCtx) planGroupBy(p *selectPlan, c *compiler, st *sql.Select, aliases map[string]sql.Expr) error {
	gc := &compiler{x: x, sc: p.sc, aliases: aliases}
	terms := make([]sql.Expr, len(st.GroupBy))
	for k, g := range st.GroupBy {
		if i, err := ordinal(g, len(p.exprs), "GROUP BY"); err != nil {
			return err
		} else if i >= 0 {
			g = p.exprs[i]
		}
		if x.hasAggregate(g) {
			return errors.New("bangdb: aggregate functions are not allowed in GROUP BY")
		}
		f, err := gc.compile(g)
		if err != nil {
			return err
		}
		p.groupBy = append(p.groupBy, withCollation(f, gc.collationOf(g)))
		terms[k] = expandAliases(g, p.sc, aliases)
	}
	if len(terms) == 0 && st.GroupSets == nil {
		return nil
	}
	var err error
	if c.group, err = newGrouping(gc, terms, st.GroupSets); err == nil && st.GroupSets != nil {
		p.groups = c.group
	}
	return err
}

func countStars(items []sql.SelectItem) int {
	n := 0
	for _, it := range items {
		if it.Star {
			n++
		}
	}
	return n
}

// ordinal returns the output column that an integer in ORDER BY or GROUP BY
// stands for, or -1 for any other expression.
func ordinal(e sql.Expr, n int, clause string) (int, error) {
	lit, ok := e.(*sql.Literal)
	if !ok {
		return -1, nil
	}
	i, ok := lit.Value.(int64)
	if !ok {
		return -1, nil
	}
	if i < 1 || i > int64(n) {
		return -1, fmt.Errorf("bangdb: %s term out of range: %d", clause, i)
	}
	return int(i) - 1, nil
}

// typeOf returns the type of a column reference or CAST (Any for the rest).
func (c *compiler) typeOf(e sql.Expr) value.Type {
	switch x := e.(type) {
	case *sql.Collate:
		return c.typeOf(x.X)
	case *sql.ColumnRef:
		if col := c.lookup(x); col != nil {
			return col.typ
		}
	case *sql.Func:
		if x.Name == "CAST" {
			if name, ok := x.Args[1].(*sql.Literal).Value.(string); ok {
				return value.ParseType(name)
			}
		}
	}
	return value.Unknown
}

func isColumn(e sql.Expr) bool { _, ok := e.(*sql.ColumnRef); return ok }

// outputName is the result column name of a select item.
func outputName(it sql.SelectItem) string {
	switch {
	case it.Alias != "":
		return it.Alias
	case isColumn(it.Expr):
		return it.Expr.(*sql.ColumnRef).Name
	}
	name := sql.FormatExpr(it.Expr)
	if _, isBin := it.Expr.(*sql.Binary); isBin {
		name = name[1 : len(name)-1]
	}
	return name
}

// evalInt evaluates a LIMIT or OFFSET.
func (x *execCtx) evalInt(e sql.Expr, what string) (int64, error) {
	f, err := (&compiler{x: x, sc: &scope{outer: x.outer}}).compile(e)
	if err != nil {
		return 0, err
	}
	v, err := f(x.newEnv(0))
	if err != nil {
		return 0, err
	}
	if s, ok := v.(string); ok {
		v, _ = value.ParseNumber(s)
	}
	n, ok := v.(int64)
	if !ok {
		if fl, isF := v.(float64); isF && fl == float64(int64(fl)) {
			return int64(fl), nil
		}
		return 0, fmt.Errorf("bangdb: %s must be an integer", what)
	}
	return n, nil
}

// limits returns the LIMIT (-1: none) and OFFSET of st.
func (x *execCtx) limits(st *sql.Select) (limit, offset int64, err error) {
	limit = -1
	if st.Limit != nil {
		if limit, err = x.evalInt(st.Limit, "LIMIT"); err != nil {
			return 0, 0, err
		}
		limit = max(limit, -1)
	}
	if st.Offset != nil {
		if offset, err = x.evalInt(st.Offset, "OFFSET"); err != nil {
			return 0, 0, err
		}
		offset = max(offset, 0)
	}
	return limit, offset, nil
}

func (x *execCtx) execSelect(st *sql.Select) (Result, error) {
	r, err := x.prepareSelect(st)
	if err != nil {
		return Result{}, err
	}
	var rows [][]any
	err = x.runSelect(r, func(vals []any) (bool, error) {
		rows = append(rows, vals)
		return true, nil
	})
	if err != nil {
		return Result{}, err
	}
	return Result{Columns: r.p.cols, Types: r.p.types, Rows: rows, outTypes: r.p.outTypes, colls: r.p.colls}, nil
}

// declType returns the declared type of an output expression that is a
// plain column reference ("" otherwise).
func (p *selectPlan) declType(e sql.Expr) string {
	ref, ok := e.(*sql.ColumnRef)
	if !ok {
		return ""
	}
	i, err := p.sc.resolve(ref.Table, ref.Name)
	if err != nil {
		return ""
	}
	l := p.levels[p.sc.cols[i].level]
	col := i - l.offset
	if col == len(l.t.Columns) {
		return "INTEGER" // rowid
	}
	c := l.t.Columns[col]
	if c.DeclType != "" {
		return c.DeclType
	}
	if c.Type == value.Any {
		return ""
	}
	return string(c.Type)
}

// selectRun is a planned SELECT ready to execute.
type selectRun struct {
	st            *sql.Select
	p             *selectPlan
	limit, offset int64

	// compound SELECT (UNION / INTERSECT / EXCEPT)
	parts []*selectRun
	ops   []string
	order []compoundOrder
}

type compoundOrder struct {
	sortKey
	col  int
	coll string
}

// compoundOrders resolves an ORDER BY whose terms are output columns, by
// position or name, with an optional COLLATE.
func compoundOrders(items []sql.OrderItem, cols, colls []string) ([]compoundOrder, error) {
	var out []compoundOrder
	for _, o := range items {
		e, coll, explicit := o.Expr, "", false
		if c, ok := e.(*sql.Collate); ok {
			e, coll, explicit = c.X, c.Name, true
		}
		col, err := ordinal(e, len(cols), "ORDER BY")
		if err != nil {
			return nil, err
		}
		if r, ok := e.(*sql.ColumnRef); ok && r.Table == "" {
			for i, name := range cols {
				if strings.EqualFold(name, r.Name) {
					col = i
					break
				}
			}
		}
		if col < 0 {
			return nil, fmt.Errorf("bangdb: ORDER BY term %s does not match any column of the result", sql.FormatExpr(o.Expr))
		}
		if !explicit && col < len(colls) {
			coll = colls[col]
		}
		out = append(out, compoundOrder{newSortKey(o, nil), col, coll})
	}
	return out, nil
}

func compareCompound(order []compoundOrder, a, b []any) int {
	for i := range order {
		o := &order[i]
		if c := o.compare(foldValue(a[o.col], o.coll), foldValue(b[o.col], o.coll)); c != 0 {
			return c
		}
	}
	return 0
}

// small reports whether the result is known to be small (a few hundred rows
// at most), so it can be produced at once instead of streamed.
func (r *selectRun) small() bool {
	if r.parts != nil {
		return false
	}
	if r.limit >= 0 && r.limit <= 256 {
		return true
	}
	p := r.p
	if p.agg && len(p.groupBy) == 0 || len(p.levels) == 0 {
		return true
	}
	if len(p.levels) != 1 || p.levels[0].virtual != nil {
		return false
	}
	switch acc := p.levels[0].acc; acc.kind {
	case accRowidEq:
		return true
	case accRowidIn:
		n, ok := acc.in.size()
		return ok && n <= 256
	case accIndex:
		return acc.ix.Unique && len(acc.prefix) == len(acc.ix.cols) ||
			acc.ix.Unique && len(acc.prefix) == len(acc.ix.cols)-1 && acc.in != nil && acc.in.sub == nil && len(acc.in.list) <= 256
	}
	return false
}

func (x *execCtx) prepareSelect(st *sql.Select) (*selectRun, error) {
	if st.With != nil {
		defer x.pushCTEs(st.With)()
	}
	if len(st.Compound) > 0 {
		return x.prepareCompound(st)
	}
	var p *selectPlan
	if x.plans != nil && x.outer == nil {
		p = x.plans.get(st, x.cat)
	}
	if p == nil {
		var err error
		if p, err = x.planSelect(st); err != nil {
			return nil, err
		}
		if x.plans != nil && x.outer == nil && p.cacheable(st) {
			x.plans.put(st, x.cat, p)
		}
	}
	limit, offset, err := x.limits(st)
	return &selectRun{st: st, p: p, limit: limit, offset: offset}, err
}

// runSelect executes a planned SELECT and passes each result row to sink,
// which returns false to stop early. Queries without sorting, grouping or
// DISTINCT stream rows as they are found; others are buffered (sorting with
// LIMIT keeps only the top rows in memory).
func (x *execCtx) runSelect(r *selectRun, sink func(vals []any) (bool, error)) error {
	if r.parts != nil {
		return x.runCompound(r, sink)
	}
	p, st, limit, offset := r.p, r.st, r.limit, r.offset
	if !p.agg && (len(p.orderBy) == 0 || p.ordered) && !st.Distinct && len(p.wins) == 0 {
		return x.runStreaming(r, sink)
	}
	e := x.newEnv(len(p.sc.cols))
	keyLess := func(a, b []any) bool {
		for k := range p.orderBy {
			if c := p.orderBy[k].compare(a[k], b[k]); c != 0 {
				return c < 0
			}
		}
		return false
	}
	var out []outRow
	sortOut := func() {
		sortStable(out, func(a, b outRow) bool { return keyLess(a.keys, b.keys) })
	}
	topK := int64(-1)
	const maxTopK = 1 << 20 // beyond that, the sorter that can spill is better
	if len(p.orderBy) > 0 && limit >= 0 && limit <= maxTopK && offset <= maxTopK && !st.Distinct {
		topK = offset + limit
	}
	emitted, skipped := int64(0), int64(0)
	stopped := false

	// Buffered rows pass DISTINCT, then ORDER BY (top-K, or a sorter that
	// spills to disk), then OFFSET / LIMIT.
	cfg := x.spillCfg()
	final := func(vals []any) error {
		if stopped {
			return nil
		}
		if skipped < offset {
			skipped++
			return nil
		}
		if limit >= 0 && emitted >= limit {
			stopped = true
			return nil
		}
		cont, err := sink(vals)
		emitted++
		stopped = !cont || limit >= 0 && emitted >= limit
		return err
	}
	var orderSort *extSorter
	if topK < 0 && len(p.orderBy) > 0 {
		orderSort = newSorter(cfg, keyLess)
		defer orderSort.Close()
	}
	nk := len(p.orderBy)
	ordered := func(row outRow) error {
		switch {
		case topK >= 0:
			out = append(out, row)
			if int64(len(out)) >= 2*topK+1024 {
				sortOut()
				out = out[:topK]
			}
			return nil
		case orderSort != nil:
			return orderSort.Add(append(row.keys[:nk:nk], row.vals...))
		}
		return final(row.vals)
	}
	var seen map[string]bool
	seenBytes := 0
	var distinctSort *extSorter
	if st.Distinct {
		seen = map[string]bool{}
		distinctSort = newSorter(cfg, func(a, b []any) bool { return bytes.Compare(a[0].([]byte), b[0].([]byte)) < 0 })
		defer distinctSort.Close()
	}
	stage := func(row outRow) error {
		if !st.Distinct {
			return ordered(row)
		}
		var k []byte
		for i, v := range row.vals {
			k = value.AppendEqualKey(k, foldValue(v, p.colls[i]))
		}
		if seen[string(k)] {
			return nil
		}
		if cfg.limit <= 0 || seenBytes < cfg.limit/2 {
			seen[string(k)] = true
			seenBytes += 2*len(k) + 96
			return ordered(row)
		}
		// Too many distinct rows to remember: sort the rest by value and
		// drop adjacent duplicates at the end.
		rec := append([]any{k}, row.keys...)
		return distinctSort.Add(append(rec, row.vals...))
	}
	project := func() error {
		vals := make([]any, len(p.items))
		for i, f := range p.items {
			v, err := f(e)
			if err != nil {
				return err
			}
			vals[i] = v
		}
		row := outRow{vals: vals}
		if len(p.orderBy) > 0 {
			row.keys = make([]any, len(p.orderBy))
			for i, o := range p.orderBy {
				if o.outIdx >= 0 {
					row.keys[i] = foldValue(vals[o.outIdx], o.coll)
					continue
				}
				v, err := o.fn(e)
				if err != nil {
					return err
				}
				row.keys[i] = v
			}
		}
		return stage(row)
	}
	// With window functions the rows are collected first; they are
	// projected once the windows are computed.
	var winRows []winRow
	produce := project
	if len(p.wins) > 0 {
		produce = func() error {
			r, err := collectWindowRow(p.wins, e)
			winRows = append(winRows, r)
			return err
		}
	}

	if !p.agg {
		emit := func() (bool, error) {
			if err := produce(); err != nil {
				return false, err
			}
			return !stopped, nil
		}
		if len(p.levels) == 0 {
			if ok, err := passes(p.final, e); err != nil {
				return err
			} else if ok {
				if _, err := emit(); err != nil {
					return err
				}
			}
		} else {
			if err := x.runJoin(p.levels, p.final, e, emit); err != nil {
				return err
			}
		}
	} else if err := x.runGrouped(p, e, produce); err != nil {
		return err
	}
	if len(p.wins) > 0 {
		vals, err := computeWindows(p.wins, winRows, x.args)
		if err != nil {
			return err
		}
		for i, r := range winRows {
			e.row, e.aggs, e.group, e.wins = r.row, r.aggs, r.group, vals[i]
			if err := project(); err != nil {
				return err
			}
			winRows[i] = winRow{}
		}
	}
	if distinctSort != nil {
		it, err := distinctSort.Finish()
		if err != nil {
			return err
		}
		var last []byte
		for {
			rec, err := it.Next()
			if err != nil || rec == nil {
				if err != nil {
					return err
				}
				break
			}
			k := rec[0].([]byte)
			if last != nil && bytes.Equal(k, last) {
				continue
			}
			last = k
			if err := ordered(outRow{keys: rec[1 : 1+nk], vals: rec[1+nk:]}); err != nil {
				return err
			}
		}
	}
	if topK >= 0 {
		sortOut()
		for _, r := range out {
			if err := final(r.vals); err != nil || stopped {
				return err
			}
		}
		return nil
	}
	if orderSort != nil {
		it, err := orderSort.Finish()
		if err != nil {
			return err
		}
		for !stopped {
			rec, err := it.Next()
			if err != nil || rec == nil {
				return err
			}
			if err := final(rec[nk:]); err != nil {
				return err
			}
		}
	}
	return nil
}

// runStreaming is runSelect for queries whose rows come out in scan order
// (no grouping, DISTINCT or sorting): each row is projected and passed on
// as it is found, honouring OFFSET and LIMIT. It keeps per-run state small,
// as it serves the common short queries.
func (x *execCtx) runStreaming(r *selectRun, sink func(vals []any) (bool, error)) error {
	p := r.p
	if r.limit == 0 {
		return nil
	}
	s := streamState{x: x, p: p, sink: sink, limit: r.limit, offset: r.offset}
	s.e = &s.env
	s.e.args, s.e.x = x.args, x
	if n := len(p.sc.cols); n <= len(s.e.buf) {
		s.e.row = s.e.buf[:n:n]
	} else {
		s.e.row = make([]any, n)
	}
	if len(p.levels) == 0 {
		ok, err := passes(p.final, s.e)
		if err != nil || !ok {
			return err
		}
		_, err = s.emit()
		return err
	}
	return x.runJoin(p.levels, p.final, s.e, s.emit)
}

type streamState struct {
	x                *execCtx
	p                *selectPlan
	e                *env
	sink             func(vals []any) (bool, error)
	limit, offset    int64
	emitted, skipped int64
	env              env // s.e points here (one allocation for both)
}

func (s *streamState) emit() (bool, error) {
	if s.skipped < s.offset {
		s.skipped++
		return true, nil
	}
	vals := make([]any, len(s.p.items))
	for i, f := range s.p.items {
		v, err := f(s.e)
		if err != nil {
			return false, err
		}
		vals[i] = v
	}
	cont, err := s.sink(vals)
	s.emitted++
	return cont && err == nil && (s.limit < 0 || s.emitted < s.limit), err
}

type group struct {
	row    []any
	states []*aggState
	keys   *groupKeys // nil if there is just one grouping
}

// runGrouped aggregates in a hash table. When the groups outgrow the sort
// memory limit, rows of further groups are sorted (spilling to disk) and
// aggregated one group at a time after the in-memory groups.
func (x *execCtx) runGrouped(p *selectPlan, e *env, project func() error) error {
	groups := map[string]*group{}
	var order []*group
	newGroup := func(set int) (g *group, err error) {
		g = &group{row: append([]any(nil), e.row...)}
		for _, s := range p.aggs {
			g.states = append(g.states, newAggState(s))
		}
		if p.groups != nil {
			g.keys, err = p.groups.start(set, e)
		}
		return g, err
	}
	step := func(g *group) error {
		for i, st := range g.states {
			used, err := st.step(e)
			if err != nil {
				return err
			}
			// With MIN or MAX, the other columns come from its row.
			if i == p.bare && used && st.acc.(*extremeAcc).last {
				copy(g.row, e.row)
			}
		}
		return nil
	}
	cfg := x.spillCfg()
	used := 0
	spill := newSorter(cfg, func(a, b []any) bool { return bytes.Compare(a[0].([]byte), b[0].([]byte)) < 0 })
	defer spill.Close()
	spilling := false
	add := func(set int, key []byte) error {
		g := groups[string(key)]
		if g == nil {
			if spilling {
				return spill.Add(append([]any{key}, e.row...))
			}
			var err error
			if g, err = newGroup(set); err != nil {
				return err
			}
			groups[string(key)] = g
			order = append(order, g)
			used += 2*len(key) + rowBytes(g.row) + 160*len(g.states) + 160 // map entry, group, states
			spilling = cfg.limit > 0 && used > cfg.limit/2
		}
		return step(g)
	}
	emit := func() (bool, error) {
		var key []byte
		for _, f := range p.groupBy {
			v, err := f(e)
			if err != nil {
				return false, err
			}
			key = value.AppendEqualKey(key, v)
		}
		return true, add(0, key)
	}
	if p.groups != nil {
		// The keys of the groupings start with the number of the grouping.
		parts := make([][]byte, len(p.groupBy))
		emit = func() (bool, error) {
			for i, f := range p.groupBy {
				v, err := f(e)
				if err != nil {
					return false, err
				}
				parts[i] = value.AppendEqualKey(parts[i][:0], v)
			}
			for set, terms := range p.groups.sets {
				key := binary.BigEndian.AppendUint16(nil, uint16(set))
				for _, i := range terms {
					key = append(key, parts[i]...)
				}
				if err := add(set, key); err != nil {
					return false, err
				}
			}
			return true, nil
		}
	}
	if len(p.levels) == 0 {
		if ok, err := passes(p.final, e); err != nil {
			return err
		} else if ok {
			if _, err := emit(); err != nil {
				return err
			}
		}
	} else if err := x.runJoin(p.levels, p.final, e, emit); err != nil {
		return err
	}
	// An aggregate query without GROUP BY always yields one row, and so does
	// a grouping by nothing.
	if len(order) == 0 {
		for i := range e.row {
			e.row[i] = nil
		}
		sets := [][]int{nil}
		if p.groups != nil {
			sets = p.groups.sets
		} else if len(p.groupBy) > 0 {
			sets = nil
		}
		for set, terms := range sets {
			if len(terms) == 0 {
				g, err := newGroup(set)
				if err != nil {
					return err
				}
				order = append(order, g)
			}
		}
	} else if p.groups != nil {
		slices.SortStableFunc(order, func(a, b *group) int { return a.keys.set - b.keys.set })
	}
	finish := func(g *group) error {
		e.row, e.group = g.row, g.keys
		if p.groups != nil {
			p.groups.clear(g.keys.set, g.row)
		}
		e.aggs = make([]any, len(g.states))
		for i, st := range g.states {
			v, err := st.result()
			if err != nil {
				return err
			}
			e.aggs[i] = v
		}
		if p.having != nil {
			v, err := p.having(e)
			if err != nil {
				return err
			}
			if ok, _ := value.Truthy(v); !ok {
				return nil
			}
		}
		return project()
	}
	for _, g := range order {
		if err := finish(g); err != nil {
			return err
		}
	}
	if !spilling {
		return nil
	}
	groups, order = nil, nil
	it, err := spill.Finish()
	if err != nil {
		return err
	}
	row := make([]any, len(e.row))
	var cur *group
	var curKey []byte
	for {
		rec, err := it.Next()
		if err != nil {
			return err
		}
		if cur != nil && (rec == nil || !bytes.Equal(rec[0].([]byte), curKey)) {
			if err := finish(cur); err != nil {
				return err
			}
			cur = nil
		}
		if rec == nil {
			return nil
		}
		copy(row, rec[1:])
		e.row = row
		if cur == nil {
			curKey = rec[0].([]byte)
			set := 0
			if p.groups != nil {
				set = int(binary.BigEndian.Uint16(curKey))
			}
			if cur, err = newGroup(set); err != nil {
				return err
			}
		}
		if err := step(cur); err != nil {
			return err
		}
	}
}

// ---- EXPLAIN ----

func (x *execCtx) explain(s sql.Stmt) (Result, error) {
	res := Result{Columns: []string{"plan"}}
	add := func(line string) { res.Rows = append(res.Rows, []any{line}) }
	var levels []*level
	switch st := s.(type) {
	case *sql.Select:
		defer x.pushCTEs(st.With)()
		p, err := x.planSelect(st)
		if err != nil {
			return res, err
		}
		levels = p.levels
		if len(levels) == 0 {
			add("CONSTANT ROW")
		}
		defer func() {
			if p.agg {
				add("AGGREGATE")
			}
			if len(st.OrderBy) > 0 && !p.ordered {
				add("SORT")
			}
		}()
	case *sql.Update:
		defer x.pushCTEs(st.With)()
		items := append([]fromItem{{ref: sql.TableRef{Schema: st.Schema, Name: st.Table, Alias: st.Alias, Base: true}}}, fromItems(st.From, st.Joins)...)
		_, lv, _, err := x.buildLevels(items, st.Where, nil)
		if err != nil {
			return res, err
		}
		levels = lv
		add("UPDATE " + st.Table)
	case *sql.Delete:
		defer x.pushCTEs(st.With)()
		items := []fromItem{{ref: sql.TableRef{Schema: st.Schema, Name: st.Table, Alias: st.Alias, Base: true}}}
		_, lv, _, err := x.buildLevels(items, st.Where, nil)
		if err != nil {
			return res, err
		}
		levels = lv
		add("DELETE FROM " + st.Table)
	default:
		add(fmt.Sprintf("%T", s)[5:])
		return res, nil
	}
	for i, l := range levels {
		add(strings.Repeat("  ", i) + l.acc.desc + l.joinDesc())
	}
	return res, nil
}

// prepareCompound plans every SELECT of a UNION / INTERSECT / EXCEPT chain.
// ORDER BY may name result columns or use their ordinal positions.
func (x *execCtx) prepareCompound(st *sql.Select) (*selectRun, error) {
	head := *st
	head.With = nil // already visible
	head.Compound, head.OrderBy, head.Limit, head.Offset = nil, nil, nil, nil
	first, err := x.prepareSelect(&head)
	if err != nil {
		return nil, err
	}
	r := &selectRun{st: st, p: &selectPlan{cols: first.p.cols, types: first.p.types, outTypes: first.p.outTypes, colls: append([]string(nil), first.p.colls...)}, limit: -1, parts: []*selectRun{first}}
	for _, op := range st.Compound {
		part, err := x.prepareSelect(op.Select)
		if err != nil {
			return nil, err
		}
		if len(part.p.cols) != len(first.p.cols) {
			return nil, fmt.Errorf("bangdb: SELECTs to the left and right of %s do not have the same number of result columns", op.Op)
		}
		for i := range r.p.colls { // the leftmost collation of a column counts
			if r.p.colls[i] == "" {
				r.p.colls[i] = part.p.colls[i]
			}
		}
		r.parts = append(r.parts, part)
		r.ops = append(r.ops, op.Op)
	}
	if r.order, err = compoundOrders(st.OrderBy, r.p.cols, r.p.colls); err != nil {
		return nil, err
	}
	if x.pushed {
		for _, part := range r.parts {
			for i := range r.p.colls {
				if part.p.colls[i] != r.p.colls[i] || part.affinity(i) != r.affinity(i) {
					return nil, errNoPush
				}
			}
		}
	}
	r.limit, r.offset, err = x.limits(st)
	return r, err
}

// rowKey is equal for rows whose values compare equal.
func rowKey(vals []any, colls []string) string {
	var k []byte
	for i, v := range vals {
		if i < len(colls) {
			v = foldValue(v, colls[i])
		}
		k = value.AppendEqualKey(k, v)
	}
	return string(k)
}

func (x *execCtx) runCompound(r *selectRun, sink func(vals []any) (bool, error)) error {
	collect := func(part *selectRun) ([][]any, error) {
		var rows [][]any
		err := x.runSelect(part, func(vals []any) (bool, error) {
			rows = append(rows, vals)
			return true, nil
		})
		return rows, err
	}
	distinct := func(rows [][]any) [][]any {
		seen := map[string]bool{}
		out := rows[:0]
		for _, row := range rows {
			if k := rowKey(row, r.p.colls); !seen[k] {
				seen[k] = true
				out = append(out, row)
			}
		}
		return out
	}
	rows, err := collect(r.parts[0])
	if err != nil {
		return err
	}
	for i, op := range r.ops {
		right, err := collect(r.parts[i+1])
		if err != nil {
			return err
		}
		switch op {
		case "UNION ALL":
			rows = append(rows, right...)
		case "UNION":
			rows = distinct(append(rows, right...))
		case "INTERSECT", "EXCEPT":
			in := map[string]bool{}
			for _, row := range right {
				in[rowKey(row, r.p.colls)] = true
			}
			var out [][]any
			for _, row := range distinct(rows) {
				if in[rowKey(row, r.p.colls)] == (op == "INTERSECT") {
					out = append(out, row)
				}
			}
			rows = out
		}
	}
	if len(r.order) > 0 {
		sortStable(rows, func(a, b []any) bool { return compareCompound(r.order, a, b) < 0 })
	}
	if r.offset > 0 {
		rows = rows[min(r.offset, int64(len(rows))):]
	}
	if r.limit >= 0 && int64(len(rows)) > r.limit {
		rows = rows[:r.limit]
	}
	for _, row := range rows {
		if cont, err := sink(row); err != nil || !cont {
			return err
		}
	}
	return nil
}

// useScanOrder checks whether the first table can be read in ORDER BY order
// (rowid order or the order of an index), adjusting its access path if
// needed. The nested-loop join preserves the order of the first table.
func (p *selectPlan) useScanOrder(st *sql.Select) bool {
	l := p.levels[0]
	if l.virtual != nil {
		return false
	}
	for _, l := range p.levels {
		if l.right {
			return false // rows without a partner come last
		}
	}
	var cols []int // table column positions; -1 = rowid
	var colls []string
	var dirs []bool
	c := &compiler{sc: p.sc}
	for i, o := range st.OrderBy {
		e := o.Expr
		if of := p.orderBy[i]; of.outIdx >= 0 {
			e = p.exprs[of.outIdx]
		}
		if o.NullsFlip {
			return false // an index has NULLs as the smallest values
		}
		coll := indexCollation(c.collationOf(e))
		colls = append(colls, coll)
		for {
			x, ok := e.(*sql.Collate)
			if !ok {
				break
			}
			e = x.X
		}
		ref, ok := e.(*sql.ColumnRef)
		if !ok {
			// An index expression of known type is keyed in value order.
			id, ok := keyExprOf(e, p.sc, l, 0)
			if !ok || l.t.keyExprs[-2-id].typ == typeExprAny {
				return false
			}
			cols = append(cols, id)
			dirs = append(dirs, o.Desc)
			continue
		}
		idx, err := p.sc.resolve(ref.Table, ref.Name)
		if err != nil || p.sc.cols[idx].level != 0 {
			return false
		}
		col := idx - l.offset
		if col == len(l.t.Columns) || col == l.t.RowidCol || col == l.t.timeColumn() {
			col = -1 // rowid order (a time-series table's time is its rowid order)
		} else if l.t.Columns[col].Type == value.Any {
			return false // mixed types: index order differs from value order
		}
		cols = append(cols, col)
		dirs = append(dirs, o.Desc)
	}
	// uniform reports the common direction of the given ORDER BY items.
	uniform := func(keep func(i int) bool) (desc, ok bool) {
		first := true
		for i, d := range dirs {
			if !keep(i) {
				continue
			}
			if first {
				desc, first = d, false
			} else if d != desc {
				return false, false
			}
		}
		return desc, true
	}
	all := func(int) bool { return true }
	acc := l.acc
	if len(cols) == 1 && cols[0] == -1 {
		desc := dirs[0]
		switch acc.kind {
		case accFull, accRowidRange, accTimeRange, accRowidIn:
			acc.reverse = desc
			if l.t.timeColumn() >= 0 {
				acc.desc += " (ordered by time)"
			} else {
				acc.desc += " (ordered by rowid)"
			}
			return true
		case accRowidEq:
			return true
		}
		// An index fully fixed by equality also yields rowid order.
	}
	// Index entries are ordered by (columns..., rowid), so a trailing rowid
	// matches once every index column is used.
	matches := func(ix *Index, from int, want []int) bool { // want: positions in cols
		for i, w := range want {
			pos := from + i
			switch {
			case cols[w] == -1 && pos == len(ix.cols) && i == len(want)-1:
			case pos >= len(ix.cols) || cols[w] == -1 || ix.cols[pos] != cols[w] || ix.colls[pos] != colls[w]:
				return false
			}
		}
		return true
	}
	switch acc.kind {
	case accIndex:
		if acc.in != nil {
			return false
		}
		// Columns fixed by equality are constant and can be skipped.
		eqN := len(acc.prefix)
		var rest []int
		isFixed := map[int]bool{}
		for i, c := range cols {
			for k, ec := range acc.ix.cols[:eqN] {
				isFixed[i] = isFixed[i] || ec == c && acc.ix.colls[k] == colls[i]
			}
			if !isFixed[i] {
				rest = append(rest, i)
			}
		}
		desc, ok := uniform(func(i int) bool { return !isFixed[i] })
		if !ok || !matches(acc.ix, eqN, rest) {
			return false
		}
		acc.reverse = desc
		acc.desc += " (ordered by index)"
		return true
	case accFull:
		// Reading through an index costs a row lookup per entry; it pays off
		// when LIMIT stops the scan early.
		desc, ok := uniform(all)
		if st.Limit == nil || !ok {
			return false
		}
		whole := make([]int, len(cols))
		for i := range whole {
			whole[i] = i
		}
		for _, ix := range l.indexes() {
			if ix.Where == "" && !ix.stale && matches(ix, 0, whole) {
				l.acc = &access{kind: accIndex, ix: ix, reverse: desc,
					desc: fmt.Sprintf("SCAN %s USING INDEX %s (ordered by index)", l.t.Name, ix.Name)}
				return true
			}
		}
	}
	return false
}

// explainAnalyze runs a SELECT and reports its plan with the number of
// scans, rows visited and rows passed at each level, and the run time.
func (x *execCtx) explainAnalyze(s sql.Stmt) (Result, error) {
	st, ok := s.(*sql.Select)
	if !ok {
		return Result{}, errors.New("bangdb: EXPLAIN ANALYZE supports only SELECT")
	}
	plans := x.plans
	x.plans = nil // a private plan: the counters must not be shared
	defer func() { x.plans = plans }()
	r, err := x.prepareSelect(st)
	if err != nil {
		return Result{}, err
	}
	runs := []*selectRun{r}
	if r.parts != nil {
		runs = r.parts
	}
	for _, part := range runs {
		for _, l := range part.p.levels {
			l.stats = &levelStats{}
		}
	}
	start := time.Now()
	n := 0
	if err := x.runSelect(r, func([]any) (bool, error) { n++; return true, nil }); err != nil {
		return Result{}, err
	}
	elapsed := time.Since(start)

	res := Result{Columns: []string{"plan"}}
	add := func(line string) { res.Rows = append(res.Rows, []any{line}) }
	for i, part := range runs {
		if len(runs) > 1 {
			if i > 0 {
				add(r.ops[i-1])
			}
		}
		p := part.p
		if len(p.levels) == 0 {
			add("CONSTANT ROW")
		}
		for d, l := range p.levels {
			line := strings.Repeat("  ", d) + l.acc.desc + l.joinDesc()
			add(fmt.Sprintf("%s (loops=%d scanned=%d rows=%d)", line, l.stats.loops, l.stats.scanned, l.stats.rows))
		}
		if p.agg {
			add("AGGREGATE")
		}
		if len(p.wins) > 0 {
			add("WINDOW")
		}
		if len(part.st.OrderBy) > 0 && !p.ordered {
			add("SORT")
		}
	}
	add(fmt.Sprintf("RESULT rows=%d time=%s", n, elapsed.Round(time.Microsecond)))
	return res, nil
}
