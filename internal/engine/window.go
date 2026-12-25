package engine

import (
	"fmt"
	"sort"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/value"
)

// Window functions: f(...) OVER (PARTITION BY ... ORDER BY ... frame).
//
// They are computed after WHERE, GROUP BY and HAVING: the rows the query
// produces are collected with the values the windows need, each window
// sorts them into partitions and computes its values, and the select list
// and ORDER BY are then evaluated with those values (e.wins). The query is
// therefore always buffered.

// windowArgs gives the argument counts (min, max) of the functions that
// exist only as window functions.
var windowArgs = map[string][2]int{
	"ROW_NUMBER": {0, 0}, "RANK": {0, 0}, "DENSE_RANK": {0, 0}, "PERCENT_RANK": {0, 0}, "CUME_DIST": {0, 0},
	"NTILE": {1, 1}, "LAG": {1, 3}, "LEAD": {1, 3}, "FIRST_VALUE": {1, 1}, "LAST_VALUE": {1, 1}, "NTH_VALUE": {2, 2},
}

type winSpec struct {
	name      string
	args      []evalFn
	partition []evalFn
	order     []sortKey
	frame     *winFrame // nil: the default frame
	agg       *aggSpec  // aggregate used as a window function; it reads args
}

type winFrame struct {
	rows, groups bool   // neither: RANGE
	start, end   int    // sql.UnboundedPreceding ...
	startN       evalFn // offsets of PRECEDING / FOLLOWING bounds
	endN         evalFn
	exclude      string // "", CURRENT ROW, GROUP or TIES
}

// winRow is a collected row: its environment and the window inputs.
type winRow struct {
	row, aggs []any
	group     *groupKeys
	args      [][]any  // per window: argument values
	part      [][]byte // per window: partition key
	ord       [][]any  // per window: order values
}

// hasWindow reports whether e calls a window function.
func hasWindow(e sql.Expr) bool {
	found := false
	walk(e, func(x sql.Expr) {
		if f, ok := x.(*sql.Func); ok && f.Over != nil {
			found = true
		}
	})
	return found
}

func (c *compiler) compileWindow(f *sql.Func) (evalFn, error) {
	if c.wins == nil {
		return nil, fmt.Errorf("bangdb: misuse of window function %s()", f.Name)
	}
	spec := &winSpec{name: f.Name}
	// Window inputs are evaluated in the query's row context: arguments may
	// use aggregates of a grouped query, but not other window functions.
	inner := *c
	inner.wins = nil
	if limits, ok := windowArgs[f.Name]; ok {
		switch {
		case f.Distinct || len(f.OrderBy) > 0:
			return nil, fmt.Errorf("bangdb: DISTINCT and ORDER BY are not allowed in %s()", f.Name)
		case f.Filter != nil:
			return nil, fmt.Errorf("bangdb: FILTER is only allowed on aggregate functions, not on %s()", f.Name)
		case f.Star || len(f.Args) < limits[0] || len(f.Args) > limits[1]:
			return nil, fmt.Errorf("bangdb: wrong number of arguments to %s()", f.Name)
		}
		for _, a := range f.Args {
			fn, err := inner.compile(a)
			if err != nil {
				return nil, err
			}
			spec.args = append(spec.args, fn)
		}
	} else {
		if !c.isAggregate(f.Name) {
			return nil, fmt.Errorf("bangdb: %s() is not a window function", f.Name)
		}
		agg, err := inner.aggregateSpec(f)
		if err != nil {
			return nil, err
		}
		spec.args, spec.agg = agg.inputs()
	}
	for _, p := range f.Over.PartitionBy {
		fn, err := inner.compile(p)
		if err != nil {
			return nil, err
		}
		spec.partition = append(spec.partition, withCollation(fn, inner.collationOf(p)))
	}
	var err error
	if spec.order, err = inner.compileOrder(f.Over.OrderBy); err != nil {
		return nil, err
	}
	if fr := f.Over.Frame; fr != nil {
		w := &winFrame{rows: fr.Rows, groups: fr.Groups, start: fr.Start.Kind, end: fr.End.Kind, exclude: fr.Exclude}
		for _, b := range []struct {
			bound sql.FrameBound
			fn    *evalFn
		}{{fr.Start, &w.startN}, {fr.End, &w.endN}} {
			if b.bound.N == nil {
				continue
			}
			if !fr.Rows && !fr.Groups && len(spec.order) != 1 {
				return nil, fmt.Errorf("bangdb: RANGE with an offset needs exactly one ORDER BY expression")
			}
			fn, err := (&compiler{}).compile(b.bound.N)
			if err != nil {
				return nil, fmt.Errorf("bangdb: frame offsets must be constant: %w", err)
			}
			*b.fn = fn
		}
		if fr.Groups && len(spec.order) == 0 {
			return nil, fmt.Errorf("bangdb: GROUPS needs an ORDER BY in the window")
		}
		spec.frame = w
	}
	idx := len(*c.wins)
	*c.wins = append(*c.wins, spec)
	return func(e *env) (any, error) { return e.wins[idx], nil }, nil
}

// collect returns the window inputs of the current row.
func collectWindowRow(specs []*winSpec, e *env) (winRow, error) {
	r := winRow{row: append([]any(nil), e.row...), aggs: append([]any(nil), e.aggs...), group: e.group,
		args: make([][]any, len(specs)), part: make([][]byte, len(specs)), ord: make([][]any, len(specs))}
	for i, s := range specs {
		args := make([]any, len(s.args))
		for i, f := range s.args {
			v, err := f(e)
			if err != nil {
				return r, err
			}
			args[i] = v
		}
		var part []byte
		for _, f := range s.partition {
			v, err := f(e)
			if err != nil {
				return r, err
			}
			part = value.AppendEqualKey(part, v)
		}
		ord, err := orderKeys(s.order, e)
		if err != nil {
			return r, err
		}
		r.args[i], r.part[i], r.ord[i] = args, part, ord
	}
	return r, nil
}

// computeWindows returns, per row, the values of every window function.
func computeWindows(specs []*winSpec, rows []winRow, args []any) ([][]any, error) {
	out := make([][]any, len(rows))
	for i := range out {
		out[i] = make([]any, len(specs))
	}
	for si, s := range specs {
		if err := s.compute(si, rows, out, args); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *winSpec) compute(si int, rows []winRow, out [][]any, args []any) error {
	cmpOrder := func(a, b int) int { return compareKeys(s.order, rows[a].ord[si], rows[b].ord[si]) }
	var parts [][]int // the rows of each partition
	if len(s.partition) == 0 {
		parts = [][]int{make([]int, len(rows))}
		for i := range rows {
			parts[0][i] = i
		}
	} else {
		ids := map[string]int{}
		for i := range rows {
			p, ok := ids[string(rows[i].part[si])]
			if !ok {
				p = len(parts)
				ids[string(rows[i].part[si])] = p
				parts = append(parts, nil)
			}
			parts[p] = append(parts[p], i)
		}
	}
	// Frame offsets (constant expressions).
	var startN, endN any = int64(0), int64(0)
	if f := s.frame; f != nil {
		for _, b := range []struct {
			fn  evalFn
			dst *any
		}{{f.startN, &startN}, {f.endN, &endN}} {
			if b.fn == nil {
				continue
			}
			v, err := b.fn(&env{args: args})
			if err != nil {
				return err
			}
			if f.rows || f.groups {
				if n, ok := v.(int64); !ok || n < 0 {
					return fmt.Errorf("bangdb: frame offsets must be non-negative integers")
				}
			} else if n, err := toNumber(v); err != nil || n == nil || toFloat(n) < 0 {
				return fmt.Errorf("bangdb: frame offsets must be non-negative numbers")
			} else {
				v = n
			}
			*b.dst = v
		}
	}
	for _, part := range parts {
		if len(s.order) > 0 {
			sortStable(part, func(a, b int) bool { return cmpOrder(a, b) < 0 })
		}
		if err := s.computePartition(si, rows, part, out, cmpOrder, startN, endN); err != nil {
			return err
		}
	}
	return nil
}

// computePartition computes the window over the rows of one partition (in window
// order).
func (s *winSpec) computePartition(si int, rows []winRow, part []int, out [][]any, cmpOrder func(a, b int) int, startN, endN any) error {
	n := len(part)
	// Peer groups: rows with equal ORDER BY values.
	peerStart := make([]int, n)
	peerEnd := make([]int, n)
	group := make([]int, n)
	var groupStart []int
	for i := 0; i < n; {
		j := i + 1
		for j < n && cmpOrder(part[i], part[j]) == 0 {
			j++
		}
		for k := i; k < j; k++ {
			peerStart[k], peerEnd[k], group[k] = i, j-1, len(groupStart)
		}
		groupStart = append(groupStart, i)
		i = j
	}
	groupStart = append(groupStart, n)
	// rangeBound finds the first row at or after (start) or the last row at
	// or before (end) the current value moved by off.
	rangeBound := func(k int, preceding bool, off any, start bool) (int, error) {
		key := &s.order[0]
		cur, err := toNumber(rows[part[k]].ord[si][0])
		if _, isText := rows[part[k]].ord[si][0].(string); err != nil || cur == nil || isText {
			if start { // not a number: its peers
				return peerStart[k], nil
			}
			return peerEnd[k], nil
		}
		op := "+"
		if preceding != key.desc {
			op = "-"
		}
		to, err := arith(op, cur, off)
		if err != nil { // out of the integer range
			if to, err = arith(op, toFloat(cur), off); err != nil {
				return 0, err
			}
		}
		if start {
			return sort.Search(n, func(i int) bool { return key.compare(rows[part[i]].ord[si][0], to) >= 0 }), nil
		}
		return sort.Search(n, func(i int) bool { return key.compare(rows[part[i]].ord[si][0], to) > 0 }) - 1, nil
	}
	frame := func(k int) (int, int, error) {
		f := s.frame
		if f == nil {
			if len(s.order) == 0 {
				return 0, n - 1, nil
			}
			return 0, peerEnd[k], nil
		}
		bound := func(kind int, offset any, start bool) (int, error) {
			switch kind {
			case sql.UnboundedPreceding:
				return 0, nil
			case sql.UnboundedFollowing:
				return n - 1, nil
			case sql.CurrentRow:
				switch {
				case f.rows:
					return k, nil
				case start:
					return peerStart[k], nil
				}
				return peerEnd[k], nil
			}
			preceding := kind == sql.Preceding
			if !f.rows && !f.groups {
				return rangeBound(k, preceding, offset, start)
			}
			at, last := int64(k), int64(n)
			if f.groups {
				at, last = int64(group[k]), int64(len(groupStart)-1)
			}
			off := min(offset.(int64), last+1)
			if preceding {
				off = -off
			}
			to := max(-1, min(at+off, last))
			if f.rows {
				return int(to), nil
			}
			switch {
			case to < 0:
				return -1, nil
			case start || to == last:
				return groupStart[to], nil
			}
			return groupStart[to+1] - 1, nil
		}
		a, err := bound(f.start, startN, true)
		if err != nil {
			return 0, 0, err
		}
		b, err := bound(f.end, endN, false)
		return max(a, 0), min(b, n-1), err
	}
	// excluded reports whether EXCLUDE leaves row j out of row k's frame.
	exclude := ""
	if s.frame != nil {
		exclude = s.frame.exclude
	}
	excluded := func(k, j int) bool {
		switch exclude {
		case "CURRENT ROW":
			return j == k
		case "GROUP":
			return group[j] == group[k]
		case "TIES":
			return j != k && group[j] == group[k]
		}
		return false
	}
	arg := func(k, i int) any {
		a := rows[part[k]].args[si]
		if i < len(a) {
			return a[i]
		}
		return nil
	}
	set := func(k int, v any) { out[part[k]][si] = v }

	switch s.name {
	case "ROW_NUMBER":
		for k := 0; k < n; k++ {
			set(k, int64(k+1))
		}
	case "RANK", "DENSE_RANK", "PERCENT_RANK", "CUME_DIST":
		dense := int64(0)
		for k := 0; k < n; k++ {
			if peerStart[k] == k {
				dense++
			}
			rank := int64(peerStart[k] + 1)
			switch s.name {
			case "RANK":
				set(k, rank)
			case "DENSE_RANK":
				set(k, dense)
			case "PERCENT_RANK":
				if n == 1 {
					set(k, 0.0)
				} else {
					set(k, float64(rank-1)/float64(n-1))
				}
			default:
				set(k, float64(peerEnd[k]+1)/float64(n))
			}
		}
	case "NTILE":
		for k := 0; k < n; k++ {
			b, ok := arg(k, 0).(int64)
			if !ok || b <= 0 {
				return fmt.Errorf("bangdb: argument of ntile must be a positive integer")
			}
			// Groups of size n/b, the first n%b of them one larger.
			size, extra := int64(n)/b, int64(n)%b
			pos := int64(k)
			var tile int64
			if size == 0 {
				tile = pos + 1
			} else if pos < extra*(size+1) {
				tile = pos/(size+1) + 1
			} else {
				tile = extra + (pos-extra*(size+1))/size + 1
			}
			set(k, tile)
		}
	case "LAG", "LEAD":
		for k := 0; k < n; k++ {
			off := int64(1)
			if a := arg(k, 1); a != nil {
				o, ok := a.(int64)
				if !ok || o < 0 {
					return fmt.Errorf("bangdb: the offset of %s must be a non-negative integer", s.name)
				}
				off = o
			}
			j := int64(k) - off
			if s.name == "LEAD" {
				j = int64(k) + off
			}
			if j >= 0 && j < int64(n) {
				set(k, arg(int(j), 0))
			} else {
				set(k, arg(k, 2))
			}
		}
	case "FIRST_VALUE", "LAST_VALUE", "NTH_VALUE":
		for k := 0; k < n; k++ {
			a, b, err := frame(k)
			if err != nil {
				return err
			}
			nth := int64(1)
			if s.name == "NTH_VALUE" {
				var ok bool
				if nth, ok = arg(k, 1).(int64); !ok || nth <= 0 {
					return fmt.Errorf("bangdb: the second argument of nth_value must be a positive integer")
				}
			}
			j, step := a, 1
			if s.name == "LAST_VALUE" {
				j, step = b, -1
			} else if exclude == "" {
				j = int(min(int64(a)+nth-1, int64(b)+1))
				nth = 1
			}
			set(k, nil)
			for ; a <= j && j <= b; j += step {
				if excluded(k, j) {
					continue
				}
				if nth--; nth == 0 {
					set(k, arg(j, 0))
					break
				}
			}
		}
	default: // aggregate over the frame
		e := &env{}
		step := func(st *aggState, j int) error {
			e.row = rows[part[j]].args[si]
			_, err := st.step(e)
			return err
		}
		// Frames that start at the partition's first row grow monotonically:
		// one running state suffices.
		running := exclude == "" && (s.frame == nil || s.frame.start == sql.UnboundedPreceding)
		var st *aggState
		var last any // the value for the rows up to done
		done, fresh := -1, true
		for k := 0; k < n; k++ {
			a, b, err := frame(k)
			if err != nil {
				return err
			}
			if !running || st == nil || b < done {
				st, done, fresh = newAggState(s.agg), a-1, true
			}
			for j := max(done+1, a); j <= b; j++ {
				if !excluded(k, j) {
					if err := step(st, j); err != nil {
						return err
					}
				}
				done, fresh = j, true
			}
			if fresh { // peers share the frame, and with it the value
				if last, err = st.result(); err != nil {
					return err
				}
				fresh = false
			}
			set(k, last)
		}
	}
	return nil
}

func isWindowOnly(name string) bool { _, ok := windowArgs[name]; return ok }
