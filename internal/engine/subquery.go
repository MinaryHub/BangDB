package engine

import (
	"errors"
	"fmt"
	"slices"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/value"
)

// subplan is a planned subquery. Uncorrelated subqueries are run once per
// statement and cached; correlated ones run again for every outer row.
type subplan struct {
	x          *execCtx
	run        *selectRun
	oc         *outerCtx
	correlated bool
	level      int // the last level of the query around it that it uses, or -1

	cached bool
	rows   [][]any
}

// sharedSubplan is subplan; with share, further uses of the same subquery
// (the columns of a row value) get the same plan, which then runs once.
func (c *compiler) sharedSubplan(sel *sql.Select, share bool) (*subplan, error) {
	if !share || c.x == nil {
		return c.subplan(sel)
	}
	if sp := c.x.shared[sel]; sp != nil && c.sc != nil && sp.oc.sc == c.sc {
		return sp, nil
	}
	sp, err := c.subplan(sel)
	if err == nil {
		if c.x.shared == nil {
			c.x.shared = map[*sql.Select]*subplan{}
		}
		c.x.shared[sel] = sp
	}
	return sp, err
}

func (c *compiler) subplan(sel *sql.Select) (*subplan, error) {
	if c.x == nil {
		return nil, errors.New("bangdb: subqueries are not allowed here")
	}
	sc := c.sc
	if sc == nil {
		sc = &scope{outer: c.x.outer}
	}
	oc := &outerCtx{sc: sc, c: c}
	inner := *c.x
	inner.outer = oc
	var run *selectRun
	level, err := sc.levelUsed(func() (err error) {
		run, err = inner.prepareSelect(sel)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &subplan{x: &inner, run: run, oc: oc, correlated: oc.used, level: level}, nil
}

// rows runs the subquery for the outer row e and returns up to limit rows
// (all if limit <= 0).
func (sp *subplan) results(e *env, limit int) ([][]any, error) {
	if sp.cached {
		return sp.rows, nil
	}
	sp.oc.cur = e
	var out [][]any
	err := sp.x.runSelect(sp.run, func(vals []any) (bool, error) {
		out = append(out, vals)
		return limit <= 0 || len(out) < limit, nil
	})
	if err != nil {
		return nil, err
	}
	if !sp.correlated && limit <= 0 {
		sp.cached, sp.rows = true, out
	}
	return out, nil
}

// each runs the subquery for the outer row e and passes its rows to visit,
// which returns false to stop.
func (sp *subplan) each(e *env, visit func(row []any) (bool, error)) error {
	sp.oc.cur = e
	return sp.x.runSelect(sp.run, visit)
}

func (sp *subplan) columns() int { return len(sp.run.p.cols) }

// affinity and collation describe output column i, for comparisons with it.
func (r *selectRun) affinity(i int) value.Affinity {
	if i < len(r.p.outTypes) {
		return value.AffinityOf(r.p.outTypes[i])
	}
	return value.NoAffinity
}

func (r *selectRun) collation(i int) string {
	if i < len(r.p.colls) {
		return r.p.colls[i]
	}
	return ""
}

// compileScalarSubquery: (SELECT x ...) yields the first row's value, or
// NULL when there is no row. As part of a row value it yields one of the
// columns.
func (c *compiler) compileScalarSubquery(q *sql.Subquery) (evalFn, error) {
	sp, err := c.sharedSubplan(q.Select, q.Cols > 1)
	if err != nil {
		return nil, err
	}
	want, col := max(q.Cols, 1), 0
	if q.Cols > 0 {
		col = q.Col
	}
	if sp.columns() != want {
		if want == 1 {
			return nil, fmt.Errorf("bangdb: scalar subquery returns %d columns, expected 1", sp.columns())
		}
		return nil, fmt.Errorf("bangdb: subquery returns %d columns, expected %d", sp.columns(), want)
	}
	limit := 1
	if !sp.correlated {
		limit = 0 // run once and cache
	}
	return func(e *env) (any, error) {
		rows, err := sp.results(e, limit)
		if err != nil || len(rows) == 0 {
			return nil, err
		}
		return rows[0][col], nil
	}, nil
}

func (c *compiler) compileExists(x *sql.Exists) (evalFn, error) {
	sp, err := c.subplan(x.Select)
	if err != nil {
		return nil, err
	}
	not := x.Not
	return func(e *env) (any, error) {
		rows, err := sp.results(e, 1)
		if err != nil {
			return nil, err
		}
		return boolVal((len(rows) > 0) != not), nil
	}, nil
}

// compileInSubquery: x [NOT] IN (SELECT y ...), with SQL's NULL rules; x may
// be a row value.
func (c *compiler) compileInSubquery(x *sql.In) (evalFn, error) {
	if x.Op != "" {
		return c.compileQuantified(x)
	}
	sp, err := c.sharedSubplan(x.Sub, true) // see lookupIn
	if err != nil {
		return nil, err
	}
	n := 1
	if row, ok := x.X.(*sql.Row); ok {
		n = len(row.Items)
	}
	if sp.columns() != n {
		return nil, fmt.Errorf("bangdb: subquery in IN returns %d columns, expected %d", sp.columns(), n)
	}
	// Each column is compared like x = y.
	lhs, item := make([]evalFn, n), make([]conv, n)
	for i := range lhs {
		e := x.X
		if row, ok := x.X.(*sql.Row); ok {
			e = row.Items[i]
		}
		f, err := c.compile(e)
		if err != nil {
			return nil, err
		}
		cl, cr := affinityConv(c.affinityOf(e), sp.run.affinity(i))
		coll := c.collationOf(e)
		if coll == "" {
			coll = sp.run.collation(i)
		}
		fold := collationConv(coll)
		lhs[i], item[i] = cl.then(fold).apply(e, f), cr.then(fold)
	}
	not := x.Not
	// key returns the lookup key of a row of values; null: one is NULL.
	key := func(vals []any) (k string, null bool) {
		var b []byte
		for _, v := range vals {
			if v == nil {
				return "", true
			}
			b = value.AppendEqualKey(b, v)
		}
		return string(b), false
	}
	convert := func(r []any) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = item[i].of(r[i])
		}
		return out
	}
	// matches compares with a NULL on either side: unknown unless another
	// column differs.
	matches := func(a, b []any) (hit, unknown bool) {
		for i := range a {
			if a[i] == nil || b[i] == nil {
				unknown = true
			} else if value.Compare(a[i], b[i]) != 0 {
				return false, false
			}
		}
		return !unknown, unknown
	}
	// For an uncorrelated subquery the value set is built once; the rows
	// with NULLs are kept apart.
	var set map[string]bool
	var nullRows [][]any
	return func(e *env) (any, error) {
		vals, sawNull := make([]any, n), false
		for i, f := range lhs {
			v, err := f(e)
			if err != nil {
				return nil, err
			}
			vals[i] = v
			sawNull = sawNull || v == nil
		}
		if sp.correlated {
			rows, err := sp.results(e, 0)
			if err != nil {
				return nil, err
			}
			sawNull = false
			for _, r := range rows {
				hit, unknown := matches(vals, convert(r))
				if hit {
					return boolVal(!not), nil
				}
				sawNull = sawNull || unknown
			}
			if sawNull {
				return nil, nil
			}
			return boolVal(not), nil
		}
		if set == nil {
			rows, err := sp.results(e, 0)
			if err != nil {
				return nil, err
			}
			set, nullRows = make(map[string]bool, len(rows)), nil
			for _, r := range rows {
				r = convert(r)
				if k, null := key(r); null {
					nullRows = append(nullRows, r)
				} else {
					set[k] = true
				}
			}
		}
		if !sawNull {
			if k, _ := key(vals); set[k] {
				return boolVal(!not), nil
			}
		} else if len(set) > 0 {
			// With NULLs on the left the result is unknown or false.
			if n == 1 {
				return nil, nil
			}
			rows, err := sp.results(e, 0)
			if err != nil {
				return nil, err
			}
			for _, r := range rows {
				if _, unknown := matches(vals, convert(r)); unknown {
					return nil, nil
				}
			}
			return boolVal(not), nil
		}
		for _, r := range nullRows {
			if _, unknown := matches(vals, r); unknown {
				return nil, nil
			}
		}
		return boolVal(not), nil
	}, nil
}

// compileQuantified: x op ANY (SELECT y ...) and x op ALL (SELECT y ...).
// The smallest and the largest value of the subquery decide it: if the
// comparison holds for any value, it does for one of these; if it fails for
// any, likewise.
func (c *compiler) compileQuantified(x *sql.In) (evalFn, error) {
	word := "ANY"
	if x.All {
		word = "ALL"
	}
	if _, ok := x.X.(*sql.Row); ok {
		return nil, fmt.Errorf("bangdb: row values can only be used with = ANY and != ALL, not with %s %s", x.Op, word)
	}
	sp, err := c.subplan(x.Sub)
	if err != nil {
		return nil, err
	}
	if sp.columns() != 1 {
		return nil, fmt.Errorf("bangdb: subquery in %s returns %d columns, expected 1", word, sp.columns())
	}
	lhs, err := c.compile(x.X)
	if err != nil {
		return nil, err
	}
	cl, cr := affinityConv(c.affinityOf(x.X), sp.run.affinity(0))
	coll := c.collationOf(x.X)
	if coll == "" {
		coll = sp.run.collation(0)
	}
	fold := collationConv(coll)
	lhs, cr = cl.then(fold).apply(x.X, lhs), cr.then(fold)
	op, all := x.Op, x.All
	var rows [][]any // that lo, hi and sawNull are of
	var lo, hi any
	var sawNull, known bool
	return func(e *env) (any, error) {
		v, err := lhs(e)
		if err != nil {
			return nil, err
		}
		if !known || !sp.cached {
			if rows, err = sp.results(e, 0); err != nil {
				return nil, err
			}
			lo, hi, sawNull, known = nil, nil, false, true
			for _, r := range rows {
				y := cr.of(r[0])
				if y == nil {
					sawNull = true
					continue
				}
				if lo == nil || value.Compare(y, lo) < 0 {
					lo = y
				}
				if hi == nil || value.Compare(y, hi) > 0 {
					hi = y
				}
			}
		}
		if len(rows) == 0 {
			return boolVal(all), nil
		}
		if v == nil {
			return nil, nil
		}
		if lo != nil {
			a, b := satisfies(op, value.Compare(v, lo)), satisfies(op, value.Compare(v, hi))
			if all && !(a && b) || !all && (a || b) {
				return boolVal(!all), nil
			}
		}
		if sawNull {
			return nil, nil
		}
		return boolVal(all), nil
	}, nil
}

// lookupIn reports whether cj, a condition of level lvl, is of the form
// x IN (SELECT ...) and the subquery only depends on the levels before, so
// that its values may be looked up in an index on x.
func (x *execCtx) lookupIn(c *compiler, cj sql.Expr, lvl int) bool {
	in, ok := cj.(*sql.In)
	if !ok || in.Sub == nil || in.Not || in.Op != "" || containsSubquery(in.X) {
		return false
	}
	if _, ok := in.X.(*sql.Row); ok {
		return false
	}
	sp, err := c.sharedSubplan(in.Sub, true)
	return err == nil && sp.level < lvl
}

// inSubquery returns the search for x IN (SELECT y ...), given that x is
// the key column (or expression) col of level l, or nil if the comparison
// converts x.
func (c *compiler) inSubquery(x *sql.In, l *level, col int) (*candidate, error) {
	sp, err := c.sharedSubplan(x.Sub, true)
	if err != nil || sp.columns() != 1 {
		return nil, err
	}
	aff := sp.run.affinity(0)
	convX, conv := affinityConv(c.affinityOf(x.X), aff)
	if convX != nil && !l.keepsValue(col, aff) {
		return nil, nil
	}
	coll := c.collationOf(x.X)
	if coll == "" {
		coll = sp.run.collation(0)
	}
	return &candidate{col: col, op: "IN", sub: sp, conv: conv, coll: indexCollation(coll)}, nil
}

// inValues are the values searched for by an IN condition.
type inValues struct {
	list []evalFn
	sub  *subplan
	conv conv
	vals []any // of sub, if it does not depend on the row
}

// of returns the values, each once and in ascending order, without NULL.
func (in *inValues) of(e *env) ([]any, error) {
	if in.vals != nil {
		return in.vals, nil
	}
	var vals []any
	if in.sub != nil {
		rows, err := in.sub.results(e, 0)
		if err != nil {
			return nil, err
		}
		vals = make([]any, 0, len(rows))
		for _, r := range rows {
			if v := in.conv.of(r[0]); v != nil {
				vals = append(vals, v)
			}
		}
	} else {
		vals = make([]any, 0, len(in.list))
		for _, f := range in.list {
			v, err := f(e)
			if err != nil {
				return nil, err
			}
			if v != nil {
				vals = append(vals, v)
			}
		}
	}
	slices.SortFunc(vals, value.Compare)
	vals = slices.CompactFunc(vals, func(a, b any) bool { return value.Compare(a, b) == 0 })
	if in.sub != nil && in.sub.cached {
		in.vals = vals
	}
	return vals, nil
}

// size is the number of values, if known.
func (in *inValues) size() (int, bool) { return len(in.list), in.sub == nil }

func (in *inValues) String() string {
	if in.sub != nil {
		return "SELECT ..."
	}
	return fmt.Sprintf("%d values", len(in.list))
}

// numKey is a key under which values that compare equal collide.
func numKey(v any) []byte { return value.AppendEqualKey(nil, v) }

// containsSubquery reports whether e contains a subquery.
func containsSubquery(e sql.Expr) bool {
	found := false
	walk(e, func(n sql.Expr) {
		switch x := n.(type) {
		case *sql.Subquery, *sql.Exists:
			found = true
		case *sql.In:
			found = found || x.Sub != nil
		}
	})
	return found
}
