package engine

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/value"
)

// Aggregate functions: f([DISTINCT] args [ORDER BY ...]) [FILTER (WHERE ...)],
// over the rows of a group or of a window frame.

// aggInfo describes an aggregate function: its argument counts, and how to
// start a computation.
type aggInfo struct {
	min, max int
	// keepNull: rows whose first argument is NULL count too.
	keepNull bool
	start    func(s *aggSpec) accumulator
}

// accumulator computes one aggregate. result may be called repeatedly while
// rows are added (running windows).
type accumulator interface {
	step(args []any) error
	result() (any, error)
}

// aggregates is filled in by init (its entries refer back to the compiler).
var aggregates map[string]aggInfo

func init() {
	sum := func(s *aggSpec) accumulator { return &sumAcc{name: s.name} }
	concat := func(*aggSpec) accumulator { return &concatAcc{} }
	bits := func(s *aggSpec) accumulator { return &bitAcc{op: s.name} }
	boolean := func(s *aggSpec) accumulator { return &boolAcc{or: s.name == "BOOL_OR"} }
	spread := func(s *aggSpec) accumulator { return &varAcc{name: s.name} }
	quantile := func(s *aggSpec) accumulator { return &quantileAcc{name: s.name} }
	aggregates = map[string]aggInfo{
		"COUNT":              {1, 1, false, func(*aggSpec) accumulator { return new(countAcc) }},
		"SUM":                {1, 1, false, sum},
		"AVG":                {1, 1, false, sum},
		"TOTAL":              {1, 1, false, sum},
		"MIN":                {1, 1, false, func(s *aggSpec) accumulator { return &extremeAcc{sign: -1, coll: s.coll} }},
		"MAX":                {1, 1, false, func(s *aggSpec) accumulator { return &extremeAcc{sign: 1, coll: s.coll} }},
		"GROUP_CONCAT":       {1, 2, false, concat},
		"STRING_AGG":         {2, 2, false, concat},
		"JSON_GROUP_ARRAY":   {1, 1, true, func(*aggSpec) accumulator { return &jsonArrayAcc{} }},
		"JSON_GROUP_OBJECT":  {2, 2, true, func(*aggSpec) accumulator { return &jsonObjectAcc{} }},
		"JSONB_GROUP_ARRAY":  {1, 1, true, func(*aggSpec) accumulator { return jsonbAcc{&jsonArrayAcc{}} }},
		"JSONB_GROUP_OBJECT": {2, 2, true, func(*aggSpec) accumulator { return jsonbAcc{&jsonObjectAcc{}} }},
		"BIT_AND":            {1, 1, false, bits},
		"BIT_OR":             {1, 1, false, bits},
		"BIT_XOR":            {1, 1, false, bits},
		"BOOL_AND":           {1, 1, false, boolean},
		"EVERY":              {1, 1, false, boolean},
		"BOOL_OR":            {1, 1, false, boolean},
		"VARIANCE":           {1, 1, false, spread},
		"VAR_SAMP":           {1, 1, false, spread},
		"VAR_POP":            {1, 1, false, spread},
		"STDDEV":             {1, 1, false, spread},
		"STDDEV_SAMP":        {1, 1, false, spread},
		"STDDEV_POP":         {1, 1, false, spread},
		"MEDIAN":             {1, 1, false, quantile},
		"PERCENTILE":         {2, 2, false, quantile},
		"PERCENTILE_CONT":    {2, 2, false, quantile},
		"PERCENTILE_DISC":    {2, 2, false, quantile},
	}
}

func isAggregateName(name string) bool { _, ok := aggregates[name]; return ok }

// isAggregateCall reports whether f is a call of a built-in aggregate
// function (calls of the application's own are found by isAgg).
func isAggregateCall(f *sql.Func) bool {
	if f.Over != nil || !isAggregateName(f.Name) {
		return false
	}
	// min(a, b) / max(a, b) are scalar functions.
	return !((f.Name == "MIN" || f.Name == "MAX") && len(f.Args) > 1)
}

// isAggregate reports whether name is an aggregate function, one of the
// application's included.
func (c *compiler) isAggregate(name string) bool {
	if isAggregateName(name) {
		return true
	}
	if c.x == nil || c.x.funcs == nil {
		return false
	}
	_, ok := c.x.funcs.aggregate(name)
	return ok
}

// aggSpec is one aggregate call found while compiling a grouped query.
type aggSpec struct {
	name     string
	info     aggInfo
	star     bool // COUNT(*)
	args     []evalFn
	distinct bool
	coll     string // collation of the first argument
	order    []sortKey
	filter   evalFn
}

// inputs returns the evaluators a window collects for each row; bound is the
// spec reading them back from e.row.
func (s *aggSpec) inputs() (fns []evalFn, bound *aggSpec) {
	b := *s
	slot := func(f evalFn) evalFn {
		i := len(fns)
		fns = append(fns, f)
		return func(e *env) (any, error) { return e.row[i], nil }
	}
	b.args = make([]evalFn, len(s.args))
	for i, f := range s.args {
		b.args[i] = slot(f)
	}
	b.order = append([]sortKey(nil), s.order...)
	for i := range b.order {
		b.order[i].fn = slot(b.order[i].fn)
	}
	if s.filter != nil {
		b.filter = slot(s.filter)
	}
	return fns, &b
}

// aggregateSpec compiles the call f; c evaluates the rows it reads.
func (c *compiler) aggregateSpec(f *sql.Func) (*aggSpec, error) {
	info, ok := aggregates[f.Name]
	if !ok && c.x != nil && c.x.funcs != nil {
		info, ok = c.x.funcs.aggregate(f.Name)
	}
	if !ok {
		return nil, fmt.Errorf("bangdb: no such aggregate function: %s", f.Name)
	}
	spec := &aggSpec{name: f.Name, info: info, distinct: f.Distinct, star: f.Star}
	switch {
	case f.Star:
		if f.Name != "COUNT" {
			return nil, fmt.Errorf("bangdb: %s(*) is not supported", f.Name)
		}
	case len(f.Args) < info.min && info.min == 1:
		return nil, fmt.Errorf("bangdb: %s() requires an argument", f.Name)
	case len(f.Args) < info.min || info.max >= 0 && len(f.Args) > info.max:
		want := "exactly one argument"
		if info.max != 1 {
			want = "exactly two arguments"
		}
		if info.min != info.max {
			want = "another number of arguments"
		}
		return nil, fmt.Errorf("bangdb: %s() takes %s", f.Name, want)
	case f.Distinct && len(f.Args) > 1 && f.Name != "GROUP_CONCAT" && f.Name != "STRING_AGG":
		return nil, fmt.Errorf("bangdb: DISTINCT is only allowed with one argument, not in %s()", f.Name)
	}
	for i, a := range f.Args {
		fn, err := c.compile(a)
		if err != nil {
			return nil, err
		}
		if jsonValueArg(f.Name, i) && jsonProducing(a) {
			fn = asJSONText(fn)
		}
		spec.args = append(spec.args, fn)
		if i == 0 {
			spec.coll = c.collationOf(a)
		}
	}
	var err error
	if spec.order, err = c.compileOrder(f.OrderBy); err != nil {
		return nil, err
	}
	if f.Filter != nil {
		if spec.filter, err = c.compile(f.Filter); err != nil {
			return nil, err
		}
	}
	return spec, nil
}

// aggregateOwner returns the enclosing query that the aggregate call f
// belongs to, or nil if it is that of c. As in SQLite and the standard, it is
// the innermost query with a table that the arguments use, or the one with
// the call if they use none.
func (c *compiler) aggregateOwner(f *sql.Func) *outerCtx {
	if c.sc == nil || c.sc.outer == nil || c.sc.outer.sc == nil || c.sc.outer.c == nil {
		return nil
	}
	// Compile it to see which columns are used.
	var used [][]bool
	each := func(fn func(sc *scope, o *outerCtx)) {
		fn(c.sc, nil)
		for o := c.sc.outer; o != nil && o.sc != nil; o = o.sc.outer {
			fn(o.sc, o)
		}
	}
	each(func(sc *scope, _ *outerCtx) { used, sc.used = append(used, sc.used), nil })
	(&compiler{x: c.x, sc: c.sc, aliases: c.aliases}).aggregateSpec(f) // an error will come up again
	var owner *outerCtx
	found, i := false, 0
	each(func(sc *scope, o *outerCtx) {
		now := sc.used
		sc.used = used[i]
		for slot, u := range now {
			if u {
				sc.markUsed(slot)
				if !found {
					found, owner = true, o
				}
			}
		}
		i++
	})
	return owner
}

// hasOwnAggregate reports whether e contains an aggregate call that belongs
// to the query of c.
func (c *compiler) hasOwnAggregate(e sql.Expr) bool {
	found := false
	walk(e, func(n sql.Expr) {
		if f, ok := n.(*sql.Func); ok && !found && f.Over == nil && c.isAggregate(f.Name) && (!isAggregateName(f.Name) || isAggregateCall(f)) {
			found = c.aggregateOwner(f) == nil
		}
	})
	return found
}

// compileAggregate compiles an aggregate call of a grouped query: its value
// is e.aggs[i] once the group is complete. In a subquery it may belong to an
// enclosing query, which then computes it.
func (c *compiler) compileAggregate(f *sql.Func) (evalFn, error) {
	if o := c.aggregateOwner(f); o != nil {
		fn := o.aggs[f]
		if fn == nil {
			var err error
			if fn, err = o.c.compileAggregate(f); err != nil {
				return nil, err
			}
			if o.aggs == nil {
				o.aggs = map[*sql.Func]evalFn{}
			}
			o.aggs[f] = fn
		}
		c.sc.markOuter(o)
		return o.eval(fn), nil
	}
	if c.aggs == nil {
		return nil, fmt.Errorf("bangdb: misuse of aggregate function %s()", f.Name)
	}
	spec, err := (&compiler{x: c.x, sc: c.sc, aliases: c.aliases}).aggregateSpec(f)
	if err != nil {
		return nil, err
	}
	idx := len(*c.aggs)
	*c.aggs = append(*c.aggs, spec)
	return func(e *env) (any, error) { return e.aggs[idx], nil }, nil
}

// aggState feeds the rows of a group to an accumulator, applying FILTER,
// DISTINCT and ORDER BY.
type aggState struct {
	spec  *aggSpec
	acc   accumulator
	seen  map[string]bool // DISTINCT
	items []outRow        // ORDER BY: the rows, sorted for the result
	buf   [2]any
}

func newAggState(s *aggSpec) *aggState {
	st := &aggState{spec: s, acc: s.info.start(s)}
	if s.distinct {
		st.seen = map[string]bool{}
	}
	return st
}

// step adds the current row and reports whether it was used.
func (st *aggState) step(e *env) (bool, error) {
	s := st.spec
	if s.filter != nil {
		v, err := s.filter(e)
		if err != nil {
			return false, err
		}
		if ok, _ := value.Truthy(v); !ok {
			return false, nil
		}
	}
	if s.star {
		return true, st.acc.step(nil)
	}
	args := st.buf[:0]
	for i, f := range s.args {
		v, err := f(e)
		if err != nil {
			return false, err
		}
		if i == 0 && v == nil && !s.info.keepNull {
			return false, nil
		}
		args = append(args, v)
	}
	if st.seen != nil {
		k := string(value.AppendEqualKey(nil, foldValue(plainValue(args[0]), s.coll)))
		if st.seen[k] {
			return false, nil
		}
		st.seen[k] = true
	}
	if len(s.order) > 0 {
		keys, err := orderKeys(s.order, e)
		if err != nil {
			return false, err
		}
		st.items = append(st.items, outRow{vals: append([]any(nil), args...), keys: keys})
		return true, nil
	}
	return true, st.acc.step(args)
}

func (st *aggState) result() (any, error) {
	if len(st.items) == 0 {
		return st.acc.result()
	}
	items := append([]outRow(nil), st.items...)
	sortStable(items, func(a, b outRow) bool { return compareKeys(st.spec.order, a.keys, b.keys) < 0 })
	acc := st.spec.info.start(st.spec)
	for _, it := range items {
		if err := acc.step(it.vals); err != nil {
			return nil, err
		}
	}
	return acc.result()
}

// plainValue drops the mark of a value known to be JSON.
func plainValue(v any) any {
	if j, ok := v.(jsonText); ok {
		return string(j)
	}
	return v
}

// ---- sort keys ----

// sortKey is one term of an ORDER BY.
type sortKey struct {
	fn    evalFn
	desc  bool
	nulls int // where NULLs go: -1 first, 1 last
}

func newSortKey(o sql.OrderItem, fn evalFn) sortKey {
	k := sortKey{fn: fn, desc: o.Desc, nulls: -1}
	if o.Desc != o.NullsFlip { // NULL is the smallest value
		k.nulls = 1
	}
	return k
}

// compare orders two values of the key.
func (k *sortKey) compare(a, b any) int {
	if a == nil || b == nil {
		switch {
		case a == nil && b == nil:
			return 0
		case a == nil:
			return k.nulls
		}
		return -k.nulls
	}
	c := value.Compare(a, b)
	if k.desc {
		return -c
	}
	return c
}

func compareKeys(ks []sortKey, a, b []any) int {
	for i := range ks {
		if c := ks[i].compare(a[i], b[i]); c != 0 {
			return c
		}
	}
	return 0
}

func (c *compiler) compileOrder(items []sql.OrderItem) ([]sortKey, error) {
	var out []sortKey
	for _, o := range items {
		fn, err := c.compile(o.Expr)
		if err != nil {
			return nil, err
		}
		out = append(out, newSortKey(o, withCollation(fn, c.collationOf(o.Expr))))
	}
	return out, nil
}

func orderKeys(ks []sortKey, e *env) ([]any, error) {
	out := make([]any, len(ks))
	for i, k := range ks {
		v, err := k.fn(e)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// ---- accumulators ----

type countAcc int64

func (a *countAcc) step([]any) error     { *a++; return nil }
func (a *countAcc) result() (any, error) { return int64(*a), nil }

type extremeAcc struct {
	sign int
	coll string
	best any // folded
	val  any
	last bool // the last step changed the value
}

func (a *extremeAcc) step(args []any) error {
	k := foldValue(args[0], a.coll)
	if a.last = a.best == nil || value.Compare(k, a.best)*a.sign > 0; a.last {
		a.best, a.val = k, args[0]
	}
	return nil
}
func (a *extremeAcc) result() (any, error) { return a.val, nil }

// realSum adds floats with Neumaier's compensation, so that the result does
// not depend on the rounding of each step.
type realSum struct{ sum, err float64 }

func (s *realSum) add(x float64) {
	t := s.sum + x
	if math.Abs(s.sum) > math.Abs(x) {
		s.err += (s.sum - t) + x
	} else {
		s.err += (x - t) + s.sum
	}
	s.sum = t
}

func (s *realSum) addInt(x int64) {
	const exact = 1 << 53
	if x > exact || x < -exact { // in two parts that are exact as floats
		low := x % (1 << 14)
		s.add(float64(x - low))
		x = low
	}
	s.add(float64(x))
}

func (s *realSum) total() float64 {
	if math.IsNaN(s.err) || math.IsInf(s.err, 0) {
		return s.sum
	}
	return s.sum + s.err
}

// sumAcc computes SUM, AVG and TOTAL: exactly while every value is an
// integer or a decimal.
type sumAcc struct {
	name       string
	count      int64
	sumI       int64
	sumF       realSum
	sumD       value.Decimal // exact sum once a decimal was seen
	dec        bool          // a decimal was seen
	decStarted bool          // sumD holds the sum so far
	float      bool
	ovf        bool
}

func (a *sumAcc) step(args []any) error {
	a.count++
	n, err := toNumber(args[0])
	if err != nil {
		return err
	}
	switch x := n.(type) {
	case int64:
		if !a.float && !a.ovf {
			s := a.sumI + x
			if (s > a.sumI) == (x > 0) || x == 0 {
				a.sumI = s
			} else {
				a.ovf = true
			}
		}
		a.sumF.addInt(x)
	case float64:
		a.float = true
		a.sumF.add(x)
	case value.Decimal:
		a.dec = true
		a.sumF.add(x.Float64())
	}
	if a.dec && !a.float {
		return a.addDecimal(n)
	}
	return nil
}

func (a *sumAcc) result() (any, error) {
	switch a.name {
	case "TOTAL":
		return realResult(a.sumF.total()), nil
	case "SUM":
		switch {
		case a.count == 0:
			return nil, nil
		case a.float:
			return realResult(a.sumF.total()), nil
		case a.dec:
			return a.sumD, nil
		case a.ovf:
			return nil, errors.New("bangdb: integer overflow in SUM()")
		}
		return a.sumI, nil
	}
	switch {
	case a.count == 0:
		return nil, nil
	case a.dec && !a.float:
		r, _, err := value.DecimalOp("/", a.sumD, value.DecimalFromInt(a.count))
		return r, err
	case a.float || a.ovf:
		return realResult(a.sumF.total() / float64(a.count)), nil
	}
	return float64(a.sumI) / float64(a.count), nil
}

// addDecimal adds n to the exact decimal sum. The first decimal starts it
// from the exact sum of the integers seen before.
func (a *sumAcc) addDecimal(n any) error {
	if !a.decStarted {
		if a.ovf {
			return errors.New("bangdb: integer overflow in SUM()")
		}
		a.decStarted = true
		a.sumD = value.DecimalFromInt(a.sumI)
		if _, isInt := n.(int64); isInt {
			return nil // sumI already includes n
		}
	}
	d, _ := value.ToDecimal(n)
	r, _, err := value.DecimalOp("+", a.sumD, d)
	if err != nil {
		return fmt.Errorf("bangdb: decimal overflow in SUM(): %w", err)
	}
	a.sumD = r
	return nil
}

type concatAcc struct {
	sb  strings.Builder
	any bool
}

func (a *concatAcc) step(args []any) error {
	if a.any {
		sep := ","
		if len(args) > 1 {
			sep = ""
			if args[1] != nil {
				sep = value.ToString(args[1])
			}
		}
		a.sb.WriteString(sep)
	}
	a.any = true
	a.sb.WriteString(value.ToString(args[0]))
	return nil
}

func (a *concatAcc) result() (any, error) {
	if !a.any {
		return nil, nil
	}
	return a.sb.String(), nil
}

type bitAcc struct {
	op  string
	val any
}

func (a *bitAcc) step(args []any) error {
	n, err := toInteger(args[0])
	if err != nil {
		return err
	}
	if v, ok := a.val.(int64); ok {
		switch a.op {
		case "BIT_AND":
			n &= v
		case "BIT_OR":
			n |= v
		default:
			n ^= v
		}
	}
	a.val = n
	return nil
}
func (a *bitAcc) result() (any, error) { return a.val, nil }

type boolAcc struct {
	or  bool
	val any
}

func (a *boolAcc) step(args []any) error {
	b, _ := value.Truthy(args[0])
	if a.val == nil || b == a.or {
		a.val = boolVal(b)
	}
	return nil
}
func (a *boolAcc) result() (any, error) { return a.val, nil }

// varAcc computes variances with Welford's method.
type varAcc struct {
	name     string
	n        float64
	mean, m2 float64
}

func (a *varAcc) step(args []any) error {
	v, err := toNumber(args[0])
	if err != nil {
		return err
	}
	x := toFloat(v)
	a.n++
	d := x - a.mean
	a.mean += d / a.n
	a.m2 += d * (x - a.mean)
	return nil
}

func (a *varAcc) result() (any, error) {
	n := a.n - 1
	if strings.HasSuffix(a.name, "_POP") {
		n = a.n
	}
	if n <= 0 {
		return nil, nil
	}
	v := a.m2 / n
	if strings.HasPrefix(a.name, "STDDEV") {
		v = math.Sqrt(v)
	}
	return realResult(v), nil
}

// quantileAcc computes MEDIAN(x), PERCENTILE(x, 0..100) and
// PERCENTILE_CONT / PERCENTILE_DISC(x, 0..1).
type quantileAcc struct {
	name string
	frac float64
	set  bool
	vals []any
}

func (a *quantileAcc) step(args []any) error {
	n, err := toNumber(args[0])
	if err != nil {
		return err
	}
	frac := 0.5
	if a.name != "MEDIAN" {
		limit := 1.0
		if a.name == "PERCENTILE" {
			limit = 100
		}
		p, err := toNumber(args[1])
		if err != nil {
			return err
		}
		if p == nil || toFloat(p) < 0 || toFloat(p) > limit {
			return fmt.Errorf("bangdb: the second argument of %s() must be between 0 and %v", strings.ToLower(a.name), limit)
		}
		frac = toFloat(p) / limit
	}
	if a.set && frac != a.frac {
		return fmt.Errorf("bangdb: the second argument of %s() must be the same for all rows", strings.ToLower(a.name))
	}
	a.set, a.frac = true, frac
	a.vals = append(a.vals, n)
	return nil
}

func (a *quantileAcc) result() (any, error) {
	if len(a.vals) == 0 {
		return nil, nil
	}
	v := append([]any(nil), a.vals...)
	sortStable(v, func(a, b any) bool { return value.Compare(a, b) < 0 })
	if a.name == "PERCENTILE_DISC" {
		// The first value whose cumulative share reaches the fraction.
		i := int(math.Ceil(a.frac*float64(len(v)))) - 1
		return v[max(i, 0)], nil
	}
	at := a.frac * float64(len(v)-1)
	i := int(at)
	lo := toFloat(v[i])
	if rest := at - float64(i); rest > 0 {
		return realResult(lo + (toFloat(v[i+1])-lo)*rest), nil
	}
	return lo, nil
}

type jsonArrayAcc struct{ items []any }

func (a *jsonArrayAcc) step(args []any) error {
	j, err := toJSON(args[0])
	a.items = append(a.items, j)
	return err
}

func (a *jsonArrayAcc) result() (any, error) {
	if a.items == nil {
		return "[]", nil
	}
	return jsonString(a.items), nil
}

type jsonObjectAcc struct{ obj jsonObj }

func (a *jsonObjectAcc) step(args []any) error {
	if args[0] == nil {
		return nil // no label, no member
	}
	k := value.ToString(args[0])
	j, err := toJSON(args[1])
	if err != nil {
		return err
	}
	a.obj.keys, a.obj.vals = append(a.obj.keys, k), append(a.obj.vals, j)
	return nil
}

func (a *jsonObjectAcc) result() (any, error) { return jsonString(&a.obj), nil }
