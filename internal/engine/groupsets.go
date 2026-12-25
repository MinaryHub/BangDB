package engine

import (
	"errors"
	"fmt"
	"strings"

	"github.com/knoxxr/bangdb/internal/sql"
)

// GROUP BY ROLLUP, CUBE and GROUPING SETS: the rows are grouped once by each
// of several sets of expressions. In a group, the expressions that are not
// in its set are NULL; GROUPING(expr, ...) tells these from NULLs in the
// data.

// grouping describes the GROUP BY clause of a query to its expressions.
type grouping struct {
	sc   *scope
	keys map[string]int // expression (see text) -> position in groupBy
	sets [][]int        // nil for a plain GROUP BY
	in   [][]bool       // sets, by position
	// slots are the row positions of a key that is a column; the row of a
	// group is NULL there if the key is not in its set. Other keys have a
	// function, whose value is kept with the group.
	slots [][]int
	fns   []evalFn
}

// groupKeys are the values of the key functions of a group.
type groupKeys struct {
	set  int
	vals []any
}

// text returns a string that is the same for equal expressions, however
// their columns are written.
func (g *grouping) text(e sql.Expr) string {
	if containsSubquery(e) {
		return fmt.Sprintf("%p", e)
	}
	return sql.FormatExprCols(e, func(r *sql.ColumnRef) string {
		if slots := g.columnSlots(r); slots != nil {
			return fmt.Sprint("#", slots)
		}
		return strings.ToLower(r.Table + "." + r.Name)
	})
}

func (g *grouping) columnSlots(r *sql.ColumnRef) []int {
	if slots := slotsOf(r.Name); slots != nil {
		return slots
	}
	i, err := g.sc.resolve(r.Table, r.Name)
	if err != nil {
		return nil
	}
	if r.Table == "" {
		if slots := g.sc.merged[strings.ToLower(r.Name)]; slots != nil {
			return slots
		}
	}
	return []int{i}
}

// newGrouping prepares the terms of a GROUP BY clause, in which ordinals and
// aliases have been replaced.
func newGrouping(c *compiler, terms []sql.Expr, sets [][]int) (*grouping, error) {
	g := &grouping{sc: c.sc, keys: map[string]int{}, slots: make([][]int, len(terms)), fns: make([]evalFn, len(terms))}
	first := make([]int, len(terms)) // the first term equal to each
	for i, e := range terms {
		t := g.text(e)
		if k, ok := g.keys[t]; ok {
			first[i] = k
			continue
		}
		g.keys[t], first[i] = i, i
		if r, ok := e.(*sql.ColumnRef); ok {
			g.slots[i] = g.columnSlots(r)
		}
		if g.slots[i] == nil && sets != nil {
			f, err := c.compile(e)
			if err != nil {
				return nil, err
			}
			g.fns[i] = f
		}
	}
	for _, set := range sets {
		in, keys := make([]bool, len(terms)), []int{}
		for _, i := range set {
			if k := first[i]; !in[k] {
				in[k] = true
				keys = append(keys, k)
			}
		}
		g.sets, g.in = append(g.sets, keys), append(g.in, in)
	}
	return g, nil
}

// key returns the evaluator of e if it is a term of the GROUP BY clause that
// may be missing in a group, or nil. (Columns are read from the row.)
func (g *grouping) key(e sql.Expr) evalFn {
	if g == nil || g.sets == nil {
		return nil
	}
	i, ok := g.keys[g.text(e)]
	if !ok || g.fns[i] == nil {
		return nil
	}
	return func(e *env) (any, error) { return e.group.vals[i], nil }
}

// start returns the key values of a new group of the set; e holds its first
// row.
func (g *grouping) start(set int, e *env) (*groupKeys, error) {
	k := &groupKeys{set: set}
	for i, f := range g.fns {
		if f == nil {
			continue
		}
		if k.vals == nil {
			k.vals = make([]any, len(g.fns))
		}
		if g.in[set][i] {
			v, err := f(e)
			if err != nil {
				return nil, err
			}
			k.vals[i] = v
		}
	}
	return k, nil
}

// clear sets the columns that are missing in the set to NULL.
func (g *grouping) clear(set int, row []any) {
	for i, slots := range g.slots {
		if g.in[set][i] {
			continue
		}
		for _, s := range slots {
			row[s] = nil
		}
	}
}

// compileGrouping compiles GROUPING(expr, ...): a number with a bit for each
// argument, the last one the lowest, that is set if the argument is missing
// in the group.
func (c *compiler) compileGrouping(f *sql.Func) (evalFn, error) {
	if c.group == nil {
		return nil, errors.New("bangdb: GROUPING() can only be used in a query with GROUP BY")
	}
	if f.Star || f.Distinct || f.OrderBy != nil || f.Filter != nil || len(f.Args) == 0 || len(f.Args) > 62 {
		return nil, errors.New("bangdb: GROUPING() takes terms of the GROUP BY clause")
	}
	keys := make([]int, len(f.Args))
	for i, a := range f.Args {
		k, ok := c.group.keys[c.group.text(expandAliases(a, c.sc, c.aliases))]
		if !ok {
			return nil, fmt.Errorf("bangdb: the argument %s of GROUPING() is not in the GROUP BY clause", sql.FormatExpr(a))
		}
		keys[i] = k
	}
	masks := make([]any, max(len(c.group.sets), 1))
	for s := range masks {
		n := int64(0)
		for _, k := range keys {
			n <<= 1
			if c.group.sets != nil && !c.group.in[s][k] {
				n |= 1
			}
		}
		masks[s] = n
	}
	if c.group.sets == nil {
		return func(*env) (any, error) { return masks[0], nil }, nil
	}
	return func(e *env) (any, error) { return masks[e.group.set], nil }, nil
}
