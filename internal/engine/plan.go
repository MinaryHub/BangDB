package engine

import (
	"bytes"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/store"
	"github.com/knoxxr/bangdb/internal/value"
)

// accessKind is how rows of one table are located.
type accessKind int

const (
	accFull accessKind = iota
	accRowidEq
	accRowidIn
	accRowidRange
	accIndex
	accUnion // OR of indexable conditions: union of several access paths
	accHash  // equi-join without index: hash the table once, probe per row
	// Conditions on a time-series table's time column: a rowid range
	// computed by the store (lo/hi, with "=" as lo = hi).
	accTimeRange
)

// access is the chosen access path for one table.
//
// Index paths use equality on the first len(prefix) index columns, then
// optionally an IN list or a range on the next column.
type access struct {
	kind   accessKind
	colTyp value.Type // rowid paths: Integer; index paths: type of the IN/range column
	eq     []evalFn   // rowid: = (1 element) or IN list
	lo, hi evalFn
	loInc  bool
	hiInc  bool

	ix       *Index
	prefix   []evalFn
	prefTyp  []value.Type
	prefColl []string  // collations of the prefix columns (search values are folded)
	coll     string    // collation of the IN/range column
	in       *inValues // accRowidIn, accIndex: the values of the (next) column
	desc     string

	reverse bool // visit rows in descending key order (for ORDER BY ... DESC)
	// covering: the query uses only columns stored in the index key, so
	// rows are built from index entries without reading the table.
	covering bool
	// cols, if not nil, are the columns of the table that the query uses:
	// the others are not read from the rows.
	cols *usedCols

	subs    []*access // accUnion
	hashCol int       // accHash: hashed column (-1 = rowid)
	// hashConv converts the hashed column's values for the comparison.
	hashConv conv
	hash     *hashTable
}

// usedCols marks the columns to read (up to the last one of them). The rows
// are stored in env.row from offset on, where the next one replaces them.
type usedCols struct {
	want   []bool
	offset int
}

// hashTable holds the rows of a table by the value of a column. Rows with
// the same value are chained in the order they were added.
type hashTable struct {
	keys   map[string]int32 // position in chains
	chains []hashChain
	rows   []hashRow
	free   []any  // the rest of a block of memory for rows
	key    []byte // reused for the key of a value
}

type hashChain struct{ first, last int32 }

type hashRow struct {
	rowid int64
	row   []any
	next  int32 // position of the next row + 1
}

func (h *hashTable) add(v any, rowid int64, row []any) {
	n := int32(len(h.rows))
	h.rows = append(h.rows, hashRow{rowid: rowid, row: row})
	h.key = value.AppendEqualKey(h.key[:0], v)
	if i, ok := h.keys[string(h.key)]; ok {
		c := &h.chains[i]
		h.rows[c.last].next = n + 1
		c.last = n
		return
	}
	h.keys[string(h.key)] = int32(len(h.chains))
	h.chains = append(h.chains, hashChain{n, n})
}

// clone copies a row into the table's memory.
func (h *hashTable) clone(row []any) []any {
	n := len(row)
	if len(h.free) < n {
		h.free = make([]any, max(n, min(64*n, 4096)))
	}
	out := h.free[:n:n]
	h.free = h.free[n:]
	copy(out, row)
	return out
}

// level is one table in a FROM/JOIN chain.
type level struct {
	t       *Table
	alias   string
	offset  int  // first slot of this table in env.row
	left    bool // LEFT or FULL JOIN
	right   bool // RIGHT or FULL JOIN
	acc     *access
	filters []evalFn    // conditions checked once this level's row is bound
	virtual [][]any     // rows of a derived table (FROM (SELECT ...))
	stats   *levelStats // set by EXPLAIN ANALYZE

	// lazy computes virtual before each run, for a derived table that
	// depends on the row of an enclosing query.
	lazy func() ([][]any, error)

	hint    string // INDEXED BY
	noIndex bool   // NOT INDEXED

	// A table-valued function (virtual is then empty, not nil): its rows
	// are computed from fnArgs for every row of the levels before it.
	fn     *tableFunc
	fnArgs []evalFn
	// lateral is a derived table computed for every row of the levels before
	// it (virtual is then empty, not nil).
	lateral *subplan

	pushed string // EXPLAIN: conditions pushed into the derived table's body
}

// levelStats counts what a join level did.
type levelStats struct {
	loops   int64 // scans started
	scanned int64 // rows visited
	rows    int64 // rows that passed the level's conditions
}

func (l *level) rowidSlot() int { return l.offset + len(l.t.Columns) }

// indexes returns the indexes the planner may use for the level's table.
func (l *level) indexes() []*Index {
	switch {
	case l.noIndex:
		return nil
	case l.hint != "":
		for _, ix := range l.t.indexes {
			if strings.EqualFold(ix.Name, l.hint) {
				return []*Index{ix}
			}
		}
	}
	return l.t.indexes
}

// joinDesc describes the kind of join for EXPLAIN.
func (l *level) joinDesc() string {
	switch {
	case l.left && l.right:
		return " (FULL JOIN)"
	case l.left:
		return " (LEFT JOIN)"
	case l.right:
		return " (RIGHT JOIN)"
	}
	return ""
}

// conjuncts splits an AND tree into its parts.
func conjuncts(e sql.Expr) []sql.Expr {
	if e == nil {
		return nil
	}
	if b, ok := e.(*sql.Binary); ok && b.Op == "AND" {
		return append(conjuncts(b.L), conjuncts(b.R)...)
	}
	if bt, ok := e.(*sql.Between); ok && !bt.Not {
		return append(conjuncts(&sql.Binary{Op: ">=", L: bt.X, R: bt.Lo}), conjuncts(&sql.Binary{Op: "<=", L: bt.X, R: bt.Hi})...)
	}
	if b, ok := e.(*sql.Binary); ok && flipOp[b.Op] != "" {
		l, isRow := b.L.(*sql.Row)
		rr, isRow2 := b.R.(*sql.Row)
		if isRow && isRow2 && len(l.Items) == len(rr.Items) && len(l.Items) > 0 {
			if b.Op == "=" { // (a, b) = (c, d) is a = c AND b = d
				var out []sql.Expr
				for i := range l.Items {
					out = append(out, conjuncts(&sql.Binary{Op: "=", L: l.Items[i], R: rr.Items[i]})...)
				}
				return out
			}
			// (a, b) > (c, d) implies a >= c, which an index can find.
			return append([]sql.Expr{e}, conjuncts(&sql.Binary{Op: b.Op[:1] + "=", L: l.Items[0], R: rr.Items[0]})...)
		}
	}
	return []sql.Expr{e}
}

// maxLevel returns the highest FROM level referenced by e (-1 if none).
func maxLevel(e sql.Expr, sc *scope) (int, error) {
	lvl := -1
	var err error
	walk(e, func(n sql.Expr) {
		if c, ok := n.(*sql.ColumnRef); ok && err == nil {
			var i int
			if i, err = sc.resolve(c.Table, c.Name); err == nil {
				lvl = max(lvl, sc.cols[i].level)
			} else if sc.isOuter(c.Table, c.Name) {
				err = nil // a constant for this query
			}
		}
	})
	return lvl, err
}

type candidate struct {
	col   int // column index in table, or -1 for rowid
	op    string
	other sql.Expr
	list  []sql.Expr
	sub   *subplan // IN (SELECT ...)
	conv  conv     // conversion of the other side (see compare.go)
	coll  string   // collation of the comparison ("" for BINARY)
}

func indexCollation(coll string) string {
	if coll == "BINARY" {
		return ""
	}
	return coll
}

// keyPartOf returns the column (or index expression) of level l that e is,
// apart from a COLLATE.
func keyPartOf(e sql.Expr, sc *scope, l *level, li int) (int, bool) {
	for {
		c, ok := e.(*sql.Collate)
		if !ok {
			break
		}
		e = c.X
	}
	if col, ok := columnOf(e, sc, l, li); ok {
		return col, true
	}
	return keyExprOf(e, sc, l, li)
}

// keepsValue reports whether the values of an index expression stay the
// same when they are compared with a column of affinity a: they are of its
// type already.
func (l *level) keepsValue(col int, a value.Affinity) bool {
	if col >= -1 {
		return false
	}
	typ := l.t.keyExprs[-2-col].typ
	return typ != typeExprAny && typ != value.Any && value.AffinityOf(typ) == a
}

// compile compiles the value searched for.
func (cd *candidate) compile(c *compiler) (evalFn, error) {
	f, err := c.compile(cd.other)
	if err != nil {
		return nil, err
	}
	return cd.conv.apply(cd.other, f), nil
}

// columnOf returns the table column referenced by e if it belongs to level l.
func columnOf(e sql.Expr, sc *scope, l *level, li int) (int, bool) {
	c, ok := e.(*sql.ColumnRef)
	if !ok {
		return 0, false
	}
	i, err := sc.resolve(c.Table, c.Name)
	if err != nil || sc.cols[i].level != li {
		return 0, false
	}
	pos := i - l.offset
	if pos == len(l.t.Columns) || pos == l.t.RowidCol {
		return -1, true // rowid
	}
	return pos, true
}

var flipOp = map[string]string{"=": "=", "<": ">", "<=": ">=", ">": "<", ">=": "<="}

// chooseAccess picks the cheapest access path for level li given the
// conditions that may be used to locate its rows.
func chooseAccess(sc *scope, l *level, li int, conds []sql.Expr, c *compiler) (*access, error) {
	byCol := map[int][]candidate{}
	for _, e := range conds {
		switch x := e.(type) {
		case *sql.Binary:
			op, ok := flipOp[x.Op]
			if !ok {
				continue
			}
			// An index can only serve a comparison made with its collation,
			// and one that does not convert the column's side.
			coll := indexCollation(c.comparisonCollation(x.L, x.R))
			affL, affR := c.affinityOf(x.L), c.affinityOf(x.R)
			convL, convR := affinityConv(affL, affR)
			if col, ok := keyPartOf(x.L, sc, l, li); ok && refsBelow(x.R, sc, li) && (convL == nil || l.keepsValue(col, affR)) {
				byCol[col] = append(byCol[col], candidate{col: col, op: x.Op, other: x.R, conv: convR, coll: coll})
			} else if col, ok := keyPartOf(x.R, sc, l, li); ok && refsBelow(x.L, sc, li) && (convR == nil || l.keepsValue(col, affL)) {
				byCol[col] = append(byCol[col], candidate{col: col, op: op, other: x.L, conv: convL, coll: coll})
			}
		case *sql.In:
			if x.Not || x.Op != "" {
				continue
			}
			if col, ok := keyPartOf(x.X, sc, l, li); ok {
				if x.Sub != nil { // see lookupIn
					cd, err := c.inSubquery(x, l, col)
					if err != nil {
						return nil, err
					}
					if cd != nil {
						byCol[col] = append(byCol[col], *cd)
					}
					continue
				}
				all := true
				for _, a := range x.List {
					all = all && refsBelow(a, sc, li)
				}
				if all {
					_, conv := affinityConv(c.affinityOf(x.X), value.NoAffinity)
					byCol[col] = append(byCol[col], candidate{col: col, op: "IN", list: x.List, conv: conv, coll: indexCollation(c.collationOf(x.X))})
				}
			}
		}
	}
	find := func(col int, coll string, ops ...string) *candidate {
		for i, cd := range byCol[col] {
			for _, op := range ops {
				if cd.op == op && cd.coll == coll {
					return &byCol[col][i]
				}
			}
		}
		return nil
	}
	compileIn := func(cd *candidate) (*inValues, error) {
		out := &inValues{sub: cd.sub, conv: cd.conv}
		for _, e := range cd.list {
			f, err := c.compile(e)
			if err != nil {
				return nil, err
			}
			out.list = append(out.list, cd.conv.apply(e, f))
		}
		return out, nil
	}
	name := l.t.Name

	// Equality on the rowid always wins.
	if cd := find(-1, "", "="); cd != nil {
		f, err := cd.compile(c)
		if err != nil {
			return nil, err
		}
		return &access{kind: accRowidEq, eq: []evalFn{f}, colTyp: value.Integer,
			desc: fmt.Sprintf("SEARCH %s USING ROWID (rowid=?)", name)}, nil
	}

	// A time-series table is located by time: its rowid order is time
	// order (and it has no indexes).
	if tc := l.t.timeColumn(); tc >= 0 && len(byCol[tc]) > 0 {
		a := &access{kind: accTimeRange, colTyp: value.Integer}
		tcName := l.t.Columns[tc].Name
		if cd := find(tc, "", "="); cd != nil {
			f, err := cd.compile(c)
			if err != nil {
				return nil, err
			}
			a.lo, a.hi, a.loInc, a.hiInc = f, f, true, true
			a.desc = fmt.Sprintf("SEARCH %s USING TIME RANGE (%s=?)", name, tcName)
			return a, nil
		}
		parts, err := setRange(a, byCol[tc], "", tcName, c)
		if err != nil {
			return nil, err
		}
		if len(parts) > 0 {
			a.desc = fmt.Sprintf("SEARCH %s USING TIME RANGE (%s)", name, strings.Join(parts, " AND "))
			return a, nil
		}
	}

	// Score every index by how much of its key the conditions pin down.
	type plan struct {
		ix    *Index
		eqN   int
		in    *candidate
		rng   bool
		score int
	}
	var best *plan
	for _, ix := range l.indexes() {
		if ix.stale {
			continue // its entries were computed differently (see refreshIndexes)
		}
		if ix.Where != "" && !impliesIndexWhere(ix, conds, sc, l, li) {
			continue // a partial index lacks the rows its WHERE excludes
		}
		p := &plan{ix: ix}
		for i, col := range ix.cols {
			if ix.types[i] == value.Any || find(col, ix.colls[i], "=") == nil {
				break
			}
			p.eqN++
		}
		if p.eqN < len(ix.cols) && ix.types[p.eqN] != value.Any {
			next := ix.cols[p.eqN]
			p.in = find(next, ix.colls[p.eqN], "IN")
			// Values of an expression of unknown type are not keyed in order.
			p.rng = p.in == nil && ix.types[p.eqN] != typeExprAny && find(next, ix.colls[p.eqN], "<", "<=", ">", ">=") != nil
		}
		switch {
		case p.eqN == len(ix.cols) && ix.Unique:
			p.score = 900
		case p.eqN > 0:
			p.score = 100 + 10*p.eqN
			if p.in != nil {
				p.score += 5
			} else if p.rng {
				p.score += 3
			}
			if ix.Unique {
				p.score++
			}
		case p.in != nil:
			p.score = 70
		case p.rng:
			p.score = 40
		default:
			continue
		}
		if best == nil || p.score > best.score || p.score == best.score && indexBetter(p.ix, p.eqN, best.ix, best.eqN) {
			best = p
		}
	}
	if best != nil && best.score == 70 && best.in.sub != nil || best == nil && find(-1, "", "IN") != nil && find(-1, "", "IN").sub != nil {
		// Looking up all values for each row of the tables before would cost
		// more than joining by hash.
		if a, err := hashAccess(sc, l, li, conds, c); a != nil || err != nil {
			return a, err
		}
	}
	rowidIn, rowidRange := find(-1, "", "IN"), find(-1, "", "<", "<=", ">", ">=") != nil
	switch {
	case best != nil && best.score >= 100:
	case rowidIn != nil:
		in, err := compileIn(rowidIn)
		if err != nil {
			return nil, err
		}
		return &access{kind: accRowidIn, in: in, colTyp: value.Integer,
			desc: fmt.Sprintf("SEARCH %s USING ROWID (rowid IN (%v))", name, in)}, nil
	case best != nil && best.score >= 70:
	case rowidRange:
		a := &access{kind: accRowidRange, colTyp: value.Integer}
		parts, err := setRange(a, byCol[-1], "", "rowid", c)
		if err != nil {
			return nil, err
		}
		a.desc = fmt.Sprintf("SEARCH %s USING ROWID RANGE (%s)", name, strings.Join(parts, " AND "))
		return a, nil
	case best == nil:
		if a, err := orAccess(sc, l, li, conds, c); a != nil || err != nil {
			return a, err
		}
		if a, err := hashAccess(sc, l, li, conds, c); a != nil || err != nil {
			return a, err
		}
		return &access{kind: accFull, desc: "SCAN " + name}, nil
	}

	ix := best.ix
	a := &access{kind: accIndex, ix: ix}
	var parts []string
	for i, col := range ix.cols[:best.eqN] {
		f, err := find(col, ix.colls[i], "=").compile(c)
		if err != nil {
			return nil, err
		}
		a.prefix = append(a.prefix, f)
		a.prefTyp = append(a.prefTyp, ix.types[i])
		a.prefColl = append(a.prefColl, ix.colls[i])
		parts = append(parts, ix.Columns[i]+"=?")
	}
	if best.eqN < len(ix.cols) {
		next := ix.cols[best.eqN]
		a.colTyp = ix.types[best.eqN]
		a.coll = ix.colls[best.eqN]
		colName := ix.Columns[best.eqN]
		if best.in != nil {
			in, err := compileIn(best.in)
			if err != nil {
				return nil, err
			}
			a.in = in
			parts = append(parts, fmt.Sprintf("%s IN (%v)", colName, in))
		} else if best.rng {
			rp, err := setRange(a, byCol[next], a.coll, colName, c)
			if err != nil {
				return nil, err
			}
			parts = append(parts, rp...)
		}
	}
	kind := ""
	if best.rng {
		kind = " RANGE"
	}
	a.desc = fmt.Sprintf("SEARCH %s USING INDEX %s%s (%s)", name, ix.Name, kind, strings.Join(parts, " AND "))
	return a, nil
}

// indexBetter breaks a tie between two indexes that the conditions use
// equally: the one whose looked-up prefix is more selective according to
// ANALYZE statistics wins, then the one with the smaller name (so plans do
// not depend on map order).
func indexBetter(a *Index, aN int, b *Index, bN int) bool {
	sa, sb := prefixRows(a, aN), prefixRows(b, bN)
	if sa != sb {
		return sa < sb
	}
	return a.Name < b.Name
}

// prefixRows is the average number of entries per value of the first n
// columns of ix (ANALYZE), or +Inf if unknown.
func prefixRows(ix *Index, n int) float64 {
	if n > 0 && n <= len(ix.Stats) {
		return ix.Stats[n-1]
	}
	return math.Inf(1)
}

// setRange fills a's bounds from the range candidates of one column that
// compare with collation coll.
func setRange(a *access, cands []candidate, coll, colName string, c *compiler) ([]string, error) {
	var lo, hi *candidate
	for i, cd := range cands {
		if cd.coll != coll {
			continue
		}
		switch cd.op {
		case ">", ">=":
			if lo == nil {
				lo, a.loInc = &cands[i], cd.op == ">="
			}
		case "<", "<=":
			if hi == nil {
				hi, a.hiInc = &cands[i], cd.op == "<="
			}
		}
	}
	var parts []string
	var err error
	if lo != nil {
		if a.lo, err = lo.compile(c); err != nil {
			return nil, err
		}
		parts = append(parts, colName+map[bool]string{true: ">=", false: ">"}[a.loInc]+"?")
	}
	if hi != nil {
		if a.hi, err = hi.compile(c); err != nil {
			return nil, err
		}
		parts = append(parts, colName+map[bool]string{true: "<=", false: "<"}[a.hiInc]+"?")
	}
	return parts, nil
}

// disjuncts splits an OR tree into its parts.
func disjuncts(e sql.Expr) []sql.Expr {
	if b, ok := e.(*sql.Binary); ok && b.Op == "OR" {
		return append(disjuncts(b.L), disjuncts(b.R)...)
	}
	return []sql.Expr{e}
}

// orAccess handles "a = 1 OR b = 2 ...": if every disjunct of an OR
// condition can be located through the rowid or an index, the rows are the
// union of those lookups. The OR itself is still checked as a filter.
func orAccess(sc *scope, l *level, li int, conds []sql.Expr, c *compiler) (*access, error) {
	for _, e := range conds {
		parts := disjuncts(e)
		if len(parts) < 2 {
			continue
		}
		a := &access{kind: accUnion}
		var descs []string
		for _, d := range parts {
			sub, err := chooseAccess(sc, l, li, conjuncts(d), c)
			if err != nil {
				return nil, err
			}
			if sub.kind == accFull || sub.kind == accHash {
				a = nil
				break
			}
			a.subs = append(a.subs, sub)
			descs = append(descs, sub.desc)
		}
		if a != nil {
			a.desc = fmt.Sprintf("SEARCH %s USING UNION (%s)", l.t.Name, strings.Join(descs, "; "))
			return a, nil
		}
	}
	return nil, nil
}

// hashAccess picks a hash join for an inner join level that is compared for
// equality with earlier tables but has no usable index: the table is read
// once into a hash table instead of being scanned for every outer row.
func hashAccess(sc *scope, l *level, li int, conds []sql.Expr, c *compiler) (*access, error) {
	if li == 0 {
		return nil, nil
	}
	for _, e := range conds {
		b, ok := e.(*sql.Binary)
		if !ok || b.Op != "=" {
			continue
		}
		col, other := 0, sql.Expr(nil)
		if cl, ok := columnOf(b.L, sc, l, li); ok && refsBelow(b.R, sc, li) {
			col, other = cl, b.R
		} else if cr, ok := columnOf(b.R, sc, l, li); ok && refsBelow(b.L, sc, li) {
			col, other = cr, b.L
		} else {
			continue
		}
		f, err := c.compile(other)
		if err != nil {
			return nil, err
		}
		mine, theirs := c.comparison(b.L, b.R)
		if other == b.L {
			mine, theirs = theirs, mine
		}
		f = theirs.apply(other, f)
		name := "rowid"
		if col >= 0 {
			name = l.t.Columns[col].Name
		}
		return &access{kind: accHash, hashCol: col, hashConv: mine, eq: []evalFn{f},
			desc: fmt.Sprintf("SCAN %s USING HASH (%s=?)", l.t.Name, name)}, nil
	}
	return nil, nil
}

func describeOp(col, op string, n int) string {
	if op == "IN" {
		return fmt.Sprintf("%s IN (%d values)", col, n)
	}
	return col + "=?"
}

// refsBelow reports whether e only references tables before level li.
func refsBelow(e sql.Expr, sc *scope, li int) bool {
	ok := true
	walk(e, func(n sql.Expr) {
		switch x := n.(type) {
		case *sql.ColumnRef:
			i, err := sc.resolve(x.Table, x.Name)
			if err != nil && !sc.isOuter(x.Table, x.Name) || err == nil && sc.cols[i].level >= li {
				ok = false
			}
		case *sql.Func:
			if isAggregateCall(x) || volatileCall(x) {
				ok = false
			}
		case *sql.Subquery, *sql.Exists:
			ok = false
		case *sql.In:
			if x.Sub != nil {
				ok = false
			}
		}
	})
	return ok
}

// keyValue converts a search value to the key column's type. ok=false means
// no stored value can compare equal / in range using the index ordering, so
// the bound must be handled differently by the caller.
func keyValue(v any, t value.Type) (any, bool) {
	if _, scale, ok := value.DecimalSpec(t); ok {
		// Stored keys carry the column's scale: search with it. A value
		// with more digits than the column keeps equals no stored value.
		d, ok := value.ToDecimal(v)
		if !ok {
			return nil, false
		}
		r, err := d.Rescale(scale)
		if err != nil || r.Cmp(d) != 0 {
			return nil, false
		}
		return r, true
	}
	switch t {
	case typeExprAny:
		return normKeyValue(v), v != nil
	case value.Integer:
		switch x := v.(type) {
		case int64:
			return x, true
		case float64:
			if x == math.Trunc(x) && x >= math.MinInt64 && x < math.MaxInt64 {
				return int64(x), true
			}
		}
	case value.Real:
		switch x := v.(type) {
		case int64:
			return float64(x), true
		case float64:
			return x, true
		case value.Decimal:
			return x.Float64(), true
		}
	case value.Text:
		if s, ok := v.(string); ok {
			return s, true
		}
	case value.Blob:
		if b, ok := v.([]byte); ok {
			return b, true
		}
	}
	return nil, false
}

// rangeBound converts a range bound to the key type. For an INTEGER key and a
// fractional bound it rounds toward the inside of the range. ok=false means
// the bound cannot be used and the range must stay open on that side.
func rangeBound(v any, t value.Type, lower bool, inc bool) (any, bool, bool) {
	if f, isF := v.(float64); isF && t == value.Integer && f != math.Trunc(f) && !math.IsNaN(f) {
		if lower {
			f = math.Ceil(f)
		} else {
			f = math.Floor(f)
		}
		if f < math.MinInt64 || f >= math.MaxInt64 {
			return nil, false, inc
		}
		return int64(f), true, true
	}
	if _, scale, isDec := value.DecimalSpec(t); isDec {
		// A bound with more digits than the column: round toward the
		// inside of the range (stored values cannot fall in between).
		if d, ok := value.ToDecimal(v); ok {
			r, err := d.Rescale(scale)
			if err != nil {
				return nil, false, inc
			}
			switch c := r.Cmp(d); {
			case c == 0:
				return r, true, inc
			case lower && c < 0, !lower && c > 0: // rounded outward: step back in
				one := value.Decimal{Unscaled: 1, Scale: uint8(scale)}
				op := "+"
				if !lower {
					op = "-"
				}
				if r, _, err = value.DecimalOp(op, r, one); err != nil {
					return nil, false, inc
				}
			}
			return r, true, true
		}
	}
	k, ok := keyValue(v, t)
	return k, ok, inc
}

// scan feeds every row located by acc to fn. fn returns false to stop.
// With acc.cols, the row is only valid during the call.
func (x *execCtx) scan(t *Table, acc *access, e *env, visit func(rowid int64, row []any) (bool, error)) error {
	// emit visits the row with the given rowid, if it exists.
	emit := func(rowid int64) (bool, error) {
		if err := x.tick(); err != nil {
			return false, err
		}
		row, ok, err := x.getCols(t, rowid, acc.cols, e)
		if err != nil || !ok {
			return err == nil, err
		}
		return visit(rowid, row)
	}
	switch acc.kind {
	case accRowidEq:
		// The common point lookup, without the emit closure.
		v, err := acc.eq[0](e)
		if err != nil {
			return err
		}
		k, ok := keyValue(v, value.Integer)
		if !ok {
			return nil // NULL or incomparable type: cannot be equal
		}
		if err := x.tick(); err != nil {
			return err
		}
		row, found, err := x.getCols(t, k.(int64), acc.cols, e)
		if err != nil || !found {
			return err
		}
		_, err = visit(k.(int64), row)
		return err
	case accRowidIn:
		vals, err := acc.in.of(e)
		if err != nil {
			return err
		}
		if x.scanInstead(t, acc, len(vals)) {
			break
		}
		for i := range vals {
			if acc.reverse {
				i = len(vals) - 1 - i
			}
			k, ok := keyValue(vals[i], value.Integer)
			if !ok {
				continue // of another type: cannot be equal
			}
			if cont, err := emit(k.(int64)); err != nil || !cont {
				return err
			}
		}
		return nil
	case accIndex:
		if acc.in != nil && acc.in.sub != nil {
			vals, err := acc.in.of(e)
			if err != nil {
				return err
			}
			if x.scanInstead(t, acc, len(vals)) {
				if len(acc.prefix) == 0 {
					break
				}
				all := *acc // the entries with the prefix
				all.in = nil
				acc = &all
			}
		}
		if !acc.covering {
			return x.scanIndex(acc, e, emit)
		}
		row := make([]any, len(t.Columns))
		return x.scanIndex(acc, e, func(rowid int64) (bool, error) {
			vals, ok := value.DecodeKey(x.keyPart, len(acc.ix.cols))
			if x.keyPart == nil || !ok {
				return emit(rowid) // a long key stored cut: read the row
			}
			if err := x.tick(); err != nil {
				return false, err
			}
			for i, c := range acc.ix.cols {
				if c >= 0 {
					row[c] = vals[i]
				}
			}
			if t.RowidCol >= 0 {
				row[t.RowidCol] = rowid
			}
			return visit(rowid, row)
		})
	case accTimeRange:
		var lo, hi any
		for _, b := range []struct {
			f evalFn
			v *any
		}{{acc.lo, &lo}, {acc.hi, &hi}} {
			if b.f == nil {
				continue
			}
			v, err := b.f(e)
			if err != nil || v == nil {
				return err // a comparison with NULL matches nothing
			}
			*b.v = v
		}
		from, to, ok := x.rows(t).(store.TimeKeyer).RowidRange(lo, acc.loInc, hi, acc.hiInc)
		if !ok {
			from, to = store.MinRowid, store.MaxRowid // not a number: filters decide
		}
		return x.scanCols(t, from, to, acc.reverse, acc.cols, e, visit)
	case accUnion:
		return x.scanUnion(t, acc, e, visit)
	case accRowidRange:
		lo, hi := int64(store.MinRowid), int64(store.MaxRowid)
		if acc.lo != nil {
			v, err := acc.lo(e)
			if err != nil {
				return err
			}
			if v == nil {
				return nil
			}
			if k, ok, inc := rangeBound(v, value.Integer, true, acc.loInc); ok {
				lo = k.(int64)
				if !inc {
					if lo == math.MaxInt64 {
						return nil
					}
					lo++
				}
			}
		}
		if acc.hi != nil {
			v, err := acc.hi(e)
			if err != nil {
				return err
			}
			if v == nil {
				return nil
			}
			if k, ok, inc := rangeBound(v, value.Integer, false, acc.hiInc); ok {
				hi = k.(int64)
				if !inc {
					if hi == math.MinInt64 {
						return nil
					}
					hi--
				}
			}
		}
		return x.scanCols(t, lo, hi, acc.reverse, acc.cols, e, visit)
	}
	return x.scanCols(t, store.MinRowid, store.MaxRowid, acc.reverse, acc.cols, e, visit)
}

// scanInstead reports whether looking up n values of an IN condition costs
// more than reading all the rows that it would choose from.
func (x *execCtx) scanInstead(t *Table, acc *access, n int) bool {
	if n < 100 {
		return false
	}
	size, err := x.rows(t).EstimateRows()
	if err != nil {
		return false
	}
	rows, cost := float64(size), 4*float64(n)
	if k := len(acc.prefix); k > 0 && k <= len(acc.ix.Stats) {
		rows = acc.ix.Stats[k-1]
	} else if k > 0 {
		rows /= math.Pow(10, float64(k))
	}
	return cost > rows
}

// getCols returns the columns cols of a row, stored in e.
func (x *execCtx) getCols(t *Table, rowid int64, cols *usedCols, e *env) ([]any, bool, error) {
	if cols != nil {
		if r, ok := x.rows(t).(store.ColumnReader); ok {
			row := e.row[cols.offset : cols.offset+len(t.Columns)]
			n, ok, err := r.GetCols(rowid, row, cols.want)
			if err != nil || !ok {
				return nil, false, err
			}
			padCols(t, row, n)
			return row, true, nil
		}
	}
	return x.getRow(t, rowid)
}

// scanCols is scanRows for the columns cols of the rows, stored in e.
func (x *execCtx) scanCols(t *Table, lo, hi int64, desc bool, cols *usedCols, e *env, visit func(rowid int64, row []any) (bool, error)) error {
	if cols != nil {
		if r, ok := x.rows(t).(store.ColumnReader); ok {
			row := e.row[cols.offset : cols.offset+len(t.Columns)]
			return r.ScanCols(lo, hi, desc, row, cols.want, func(rowid int64, n int) (bool, error) {
				if err := x.tick(); err != nil {
					return false, err
				}
				padCols(t, row, n)
				return visit(rowid, row)
			})
		}
	}
	return x.scanRows(t, lo, hi, desc, visit)
}

// padCols is padRow for a row stored in place that had n columns.
func padCols(t *Table, row []any, n int) {
	for ; n < len(row); n++ {
		row[n] = t.Columns[n].defConst
	}
}

// scanHash probes the level's hash table (built on first use).
func (x *execCtx) scanHash(l *level, e *env, visit func(rowid int64, row []any) (bool, error)) error {
	acc := l.acc
	if acc.hash == nil {
		acc.hash = &hashTable{keys: map[string]int32{}}
		add := func(rowid int64, row []any) (bool, error) {
			k := any(rowid)
			if acc.hashCol >= 0 {
				k = row[acc.hashCol]
			}
			if k = acc.hashConv.of(k); k != nil {
				if acc.cols != nil { // the row is overwritten by the next one
					row = acc.hash.clone(row[:len(acc.cols.want)])
				}
				acc.hash.add(k, rowid, row)
			}
			return true, nil
		}
		var err error
		if l.virtual != nil {
			for i, row := range l.virtual {
				if _, err = add(int64(i+1), row); err != nil {
					break
				}
			}
		} else {
			err = x.scan(l.t, &access{kind: accFull, cols: acc.cols}, e, add)
		}
		if err != nil {
			acc.hash = nil
			return err
		}
	}
	v, err := acc.eq[0](e)
	if err != nil || v == nil {
		return err
	}
	h := acc.hash
	h.key = value.AppendEqualKey(h.key[:0], v)
	i, ok := h.keys[string(h.key)]
	if !ok {
		return nil
	}
	for n := h.chains[i].first + 1; n > 0; {
		hr := &h.rows[n-1]
		if cont, err := visit(hr.rowid, hr.row); err != nil || !cont {
			return err
		}
		n = hr.next
	}
	return nil
}

// scanUnion visits the rows found by any of several access paths, once
// each, in rowid order.
func (x *execCtx) scanUnion(t *Table, acc *access, e *env, visit func(rowid int64, row []any) (bool, error)) error {
	rows := map[int64][]any{}
	for _, sub := range acc.subs {
		err := x.scan(t, sub, e, func(rowid int64, row []any) (bool, error) {
			if sub.cols != nil {
				row = append([]any(nil), row...)
			}
			rows[rowid] = row
			return true, nil
		})
		if err != nil {
			return err
		}
	}
	ids := make([]int64, 0, len(rows))
	for id := range rows {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		if cont, err := visit(id, rows[id]); err != nil || !cont {
			return err
		}
	}
	return nil
}

// scanLevel visits the rows of one FROM level.
func (x *execCtx) scanLevel(l *level, e *env, visit func(rowid int64, row []any) (bool, error)) error {
	if l.acc.kind == accHash {
		return x.scanHash(l, e, visit)
	}
	if l.fn != nil {
		args := make([]any, len(l.fnArgs))
		for i, f := range l.fnArgs {
			v, err := f(e)
			if err != nil {
				return err
			}
			args[i] = v
		}
		n := int64(0)
		emit := func(row []any) (bool, error) {
			if err := x.tick(); err != nil {
				return false, err
			}
			n++
			return visit(n, row)
		}
		if l.fn.xrows != nil {
			return l.fn.xrows(x, args, emit)
		}
		return l.fn.rows(args, emit)
	}
	if l.lateral != nil {
		n := int64(0)
		return l.lateral.each(e, func(row []any) (bool, error) {
			n++
			return visit(n, row)
		})
	}
	if l.virtual == nil {
		return x.scan(l.t, l.acc, e, visit)
	}
	for i, row := range l.virtual {
		if err := x.tick(); err != nil {
			return err
		}
		if cont, err := visit(int64(i+1), row); err != nil || !cont {
			return err
		}
	}
	return nil
}

// scanIndex visits the rows located by an index access path: equality on
// the leading columns, then an IN list or a range on the next column. Rows
// are emitted while the index is traversed, so LIMIT can stop early (DML
// collects its targets before modifying anything).
func (x *execCtx) scanIndex(acc *access, e *env, emit func(int64) (bool, error)) error {
	var prefix []byte
	for i, f := range acc.prefix {
		v, err := f(e)
		if err != nil {
			return err
		}
		k, ok := keyValue(v, acc.prefTyp[i])
		if !ok {
			return nil // NULL or incomparable: no row can be equal
		}
		prefix = value.AppendKey(prefix, foldValue(k, acc.prefColl[i]))
	}
	if len(acc.prefix) == len(acc.ix.cols) {
		prefix, _ = truncKey(prefix) // the whole key: find it by hash
	} else {
		prefix, _ = groupKey(prefix)
	}
	tree := x.index(acc.ix)
	// collect returns the row ids of entries from start on that keep the
	// prefix, as long as accept says so.
	collect := func(start, prefix []byte, accept func(key []byte) (keep, more bool)) error {
		out := x.keyOrder(acc.ix, false, emit)
		c := tree.Seek(start)
		for ; c.Valid() && bytes.HasPrefix(c.Key(), prefix); c.Next() {
			if err := x.tick(); err != nil {
				return err
			}
			keep, more := true, true
			if accept != nil {
				keep, more = accept(c.Key())
			}
			if !more {
				break
			}
			if keep {
				if cont, err := out.push(c.Key()); err != nil || !cont {
					return err
				}
			}
		}
		if err := c.Err(); err != nil {
			return err
		}
		_, err := out.flush()
		return err
	}
	clone := func(b []byte) []byte { return append([]byte(nil), b...) }
	// bound appends a range bound to the prefix; trunc reports that it was
	// cut, so that entries sharing it must not be excluded by the scan (the
	// level's filters check the real condition).
	bound := func(k any) (b []byte, trunc bool) {
		return groupKey(value.AppendKey(clone(prefix), foldValue(k, acc.coll)))
	}

	if acc.in != nil {
		vals, err := acc.in.of(e)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, v := range vals {
			k, ok := keyValue(v, acc.colTyp)
			if !ok {
				continue
			}
			p, _ := bound(k)
			if len(acc.prefix)+1 == len(acc.ix.cols) {
				p, _ = truncKey(value.AppendKey(clone(prefix), foldValue(k, acc.coll)))
			}
			if seen[string(p)] {
				continue
			}
			seen[string(p)] = true
			if err := collect(p, p, nil); err != nil {
				return err
			}
		}
		return nil
	}
	if acc.reverse {
		return x.scanIndexReverse(acc, e, tree, prefix, emit)
	}
	if acc.lo == nil && acc.hi == nil {
		return collect(prefix, prefix, nil)
	}
	start, _ := groupKey(append(clone(prefix), value.MinNonNullKey...)) // NULLs never satisfy a range
	var lowPrefix, stop []byte
	stopInc := false
	if acc.lo != nil {
		v, err := acc.lo(e)
		if err != nil || v == nil {
			return err
		}
		if k, ok, inc := rangeBound(v, acc.colTyp, true, acc.loInc); ok {
			var trunc bool
			start, trunc = bound(k)
			if !inc && !trunc {
				lowPrefix = start
			}
		}
	}
	if acc.hi != nil {
		v, err := acc.hi(e)
		if err != nil || v == nil {
			return err
		}
		if k, ok, inc := rangeBound(v, acc.colTyp, false, acc.hiInc); ok {
			var trunc bool
			stop, trunc = bound(k)
			stopInc = inc || trunc
		}
	}
	return collect(start, prefix, func(key []byte) (bool, bool) {
		if lowPrefix != nil && bytes.HasPrefix(key, lowPrefix) {
			return false, true
		}
		if stop != nil {
			if bytes.HasPrefix(key, stop) {
				return stopInc, stopInc
			}
			if bytes.Compare(key, stop) > 0 {
				return false, false
			}
		}
		return true, true
	})
}

// maxSuffix sorts after every key that starts with a given prefix (value
// tags are < 0xFF and a rowid suffix is 8 bytes).
var maxSuffix = []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}

// scanIndexReverse is scanIndex in descending key order (no IN lists).
func (x *execCtx) scanIndexReverse(acc *access, e *env, tree store.IndexStore, prefix []byte, emit func(int64) (bool, error)) error {
	clone := func(b []byte) []byte { return append([]byte(nil), b...) }
	bound := func(k any) (b []byte, trunc bool) {
		return groupKey(value.AppendKey(clone(prefix), foldValue(k, acc.coll)))
	}
	upper := append(clone(prefix), maxSuffix...)
	var lower []byte // stop below this key
	lowerExcl := false
	if acc.lo != nil || acc.hi != nil {
		lower, _ = groupKey(append(clone(prefix), value.MinNonNullKey...)) // NULLs never satisfy a range
	}
	if acc.hi != nil {
		v, err := acc.hi(e)
		if err != nil || v == nil {
			return err
		}
		if k, ok, inc := rangeBound(v, acc.colTyp, false, acc.hiInc); ok {
			var trunc bool
			upper, trunc = bound(k)
			if inc || trunc {
				upper = append(upper, maxSuffix...)
			}
		}
	}
	if acc.lo != nil {
		v, err := acc.lo(e)
		if err != nil || v == nil {
			return err
		}
		if k, ok, inc := rangeBound(v, acc.colTyp, true, acc.loInc); ok {
			var trunc bool
			lower, trunc = bound(k)
			lowerExcl = !inc && !trunc
		}
	}
	out := x.keyOrder(acc.ix, true, emit)
	c := tree.SeekReverse(upper)
	for ; c.Valid() && bytes.HasPrefix(c.Key(), prefix); c.Next() {
		if err := x.tick(); err != nil {
			return err
		}
		key := c.Key()
		if lower != nil && (bytes.Compare(key, lower) < 0 || lowerExcl && bytes.HasPrefix(key, lower)) {
			break
		}
		if cont, err := out.push(key); err != nil || !cont {
			return err
		}
	}
	if err := c.Err(); err != nil {
		return err
	}
	_, err := out.flush()
	return err
}

func passes(filters []evalFn, e *env) (bool, error) {
	for _, f := range filters {
		v, err := f(e)
		if err != nil {
			return false, err
		}
		if ok, _ := value.Truthy(v); !ok {
			return false, nil
		}
	}
	return true, nil
}

// keyOrder passes index entries in scan order to emit. Entries whose key was
// truncated (see truncKey) are adjacent but ordered by hash; keyOrder
// buffers each such group and emits it sorted by the full key, so index
// order stays exact for ORDER BY.
type keyOrder struct {
	x     *execCtx
	ix    *Index
	desc  bool
	emit  func(int64) (bool, error)
	part  []byte  // truncated key part of the buffered group
	group []int64 // its row ids
}

func (x *execCtx) keyOrder(ix *Index, desc bool, emit func(int64) (bool, error)) *keyOrder {
	return &keyOrder{x: x, ix: ix, desc: desc, emit: emit}
}

func (o *keyOrder) push(key []byte) (bool, error) {
	part, id := key[:len(key)-8], value.DecodeRowID(key[len(key)-8:])
	if len(o.group) > 0 && isTruncated(part) && bytes.Equal(truncGroup(part), o.part) {
		o.group = append(o.group, id)
		return true, nil
	}
	if cont, err := o.flush(); err != nil || !cont {
		return cont, err
	}
	if isTruncated(part) {
		o.part = append(o.part[:0], truncGroup(part)...)
		o.group = append(o.group, id)
		return true, nil
	}
	o.x.keyPart = part
	cont, err := o.emit(id)
	o.x.keyPart = nil
	return cont, err
}

func (o *keyOrder) flush() (bool, error) {
	group := o.group
	o.group = o.group[:0]
	if len(group) <= 1 {
		if len(group) == 1 {
			return o.emit(group[0])
		}
		return true, nil
	}
	t := o.ix.table
	type entry struct {
		key []byte
		id  int64
	}
	entries := make([]entry, 0, len(group))
	for _, id := range group {
		row, ok, err := o.x.getRow(t, id)
		if err != nil {
			return false, err
		}
		if ok {
			entries = append(entries, entry{o.ix.fullKey(row), id})
		}
	}
	sortStable(entries, func(a, b entry) bool {
		c := bytes.Compare(a.key, b.key)
		if o.desc {
			return c > 0
		}
		return c < 0
	})
	for _, e := range entries {
		if cont, err := o.emit(e.id); err != nil || !cont {
			return cont, err
		}
	}
	return true, nil
}

// impliesIndexWhere reports whether conds (ANDed) imply the WHERE of a
// partial index: each of its terms must appear among them, written the same
// way (column references may carry this table's name or alias). A term
// "c IS NOT NULL" also follows from a comparison of c.
func impliesIndexWhere(ix *Index, conds []sql.Expr, sc *scope, l *level, li int) bool {
	where, err := sql.ParseExpr(ix.Where)
	if err != nil {
		return false
	}
	have, notNull := map[string]bool{}, map[int]bool{}
	for _, e := range conds {
		if s, ok := unqualified(e, sc, l, li); ok {
			have[s] = true
		}
		var sides []sql.Expr
		switch x := e.(type) {
		case *sql.Binary:
			if flipOp[x.Op] != "" || x.Op == "!=" {
				sides = []sql.Expr{x.L, x.R}
			}
		case *sql.In:
			if x.Sub != nil || x.Not && len(x.List) == 0 {
				continue // true for NULL if there is nothing to compare with
			}
			sides = []sql.Expr{x.X}
		case *sql.Like:
			sides = []sql.Expr{x.X}
		}
		for _, side := range sides {
			if col, ok := columnOf(side, sc, l, li); ok {
				notNull[col] = true
			}
		}
	}
	for _, term := range conjuncts(where) {
		if n, ok := term.(*sql.IsNull); ok && n.Not {
			if r, ok := n.X.(*sql.ColumnRef); ok && notNull[l.t.ColIndex(r.Name)] {
				continue
			}
		}
		text := sql.FormatExprCols(term, func(r *sql.ColumnRef) string { return l.t.columnText(r.Name) })
		if !have[text] {
			return false
		}
	}
	return true
}

// columnText is how conditions on t are written when they are compared.
func (t *Table) columnText(name string) string {
	if i := t.ColIndex(name); i >= 0 {
		name = t.Columns[i].Name
	}
	return sql.QuoteIdent(name)
}

// unqualified formats e with the plain names of its columns, if they are
// all columns of level l (and there is nothing else that varies).
func unqualified(e sql.Expr, sc *scope, l *level, li int) (string, bool) {
	ok := true
	walk(e, func(n sql.Expr) {
		switch r := n.(type) {
		case *sql.ColumnRef:
			if _, mine := columnOf(r, sc, l, li); !mine {
				ok = false
			}
		case *sql.Subquery, *sql.Exists, *sql.Param:
			ok = false
		case *sql.In:
			ok = ok && r.Sub == nil
		}
	})
	if !ok {
		return "", false
	}
	return sql.FormatExprCols(e, func(r *sql.ColumnRef) string { return l.t.columnText(r.Name) }), true
}
