package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/value"
)

// env is the runtime state an expression is evaluated against.
type env struct {
	row  []any // combined row of all tables in scope
	aggs []any // aggregate results for the current group
	// group holds the key values of a group of ROLLUP, CUBE or GROUPING SETS.
	group *groupKeys
	wins  []any // window function results for the current row
	args  []any // bound parameters
	x     *execCtx
	buf   [8]any
}

// now is the time of the statement: the same for all of its rows.
func (e *env) now() time.Time {
	if e.x == nil || e.x.clock == nil {
		return time.Now().UTC()
	}
	if e.x.clock.IsZero() {
		*e.x.clock = time.Now().UTC()
	}
	return *e.x.clock
}

// newEnv returns an env with a row of n slots (allocated together with it
// when small).
func (x *execCtx) newEnv(n int) *env {
	e := &env{args: x.args, x: x}
	if n <= len(e.buf) {
		e.row = e.buf[:n:n]
	} else {
		e.row = make([]any, n)
	}
	return e
}

type evalFn func(e *env) (any, error)

type scopeCol struct {
	table  string // alias (or table name), lower-case
	name   string
	level  int        // position of the table in the FROM list
	hidden bool       // only found if no other column has the name (rowid)
	merged bool       // the right column of USING: only found with its table's name
	coll   string     // collation of the column (NOCASE, RTRIM or "")
	rowid  bool       // the row id or its INTEGER PRIMARY KEY column
	typ    value.Type // its type, which decides how comparisons convert the other side
}

// scope maps column references to positions in env.row. outer links to
// the enclosing query when this scope belongs to a subquery.
type scope struct {
	cols  []scopeCol
	outer *outerCtx
	used  []bool // columns referenced by the query (see coveringIndexes)
	// merged maps a USING column of RIGHT and FULL JOINs (the one that is
	// found without a table's name) to the columns it then stands for: its
	// value is the first that is not NULL.
	merged map[int][]int
}

func (s *scope) merge(i int, slots []int) {
	if s.merged == nil {
		s.merged = map[int][]int{}
	}
	s.merged[i] = slots
}

// mergedSlots returns the columns that column i stands for where it is
// named without its table.
func (s *scope) mergedSlots(i int) []int {
	if slots := s.merged[i]; slots != nil {
		return slots
	}
	return []int{i}
}

// markUsed notes that the query refers to the columns.
func (s *scope) markUsed(slots ...int) {
	if len(s.used) != len(s.cols) {
		s.used = append(s.used, make([]bool, len(s.cols)-len(s.used))...)
	}
	for _, i := range slots {
		s.used[i] = true
	}
}

// levelUsed runs fn and returns the last level with a column that the
// expressions it compiles refer to, in subqueries too, or -1.
func (s *scope) levelUsed(fn func() error) (int, error) {
	before := s.used
	s.used = nil
	err := fn()
	used := s.used
	s.used = before
	lvl := -1
	for slot, u := range used {
		if u {
			s.markUsed(slot)
			lvl = max(lvl, s.cols[slot].level)
		}
	}
	return lvl, err
}

// slotRef refers to columns by their positions, for the conditions of USING:
// their tables may have no name. The value is the first that is not NULL.
func slotRef(slots ...int) *sql.ColumnRef {
	b := []byte{0}
	for _, i := range slots {
		b = binary.AppendUvarint(b, uint64(i))
	}
	return &sql.ColumnRef{Name: string(b)}
}

// slotsOf returns the positions in the name of a slotRef, or nil.
func slotsOf(name string) []int {
	if name == "" || name[0] != 0 {
		return nil
	}
	var slots []int
	for b := []byte(name[1:]); len(b) > 0; {
		i, n := binary.Uvarint(b)
		slots, b = append(slots, int(i)), b[n:]
	}
	return slots
}

// slotsFor returns the columns whose values a reference depends on: several
// for a USING column of RIGHT and FULL JOINs.
func (s *scope) slotsFor(ref *sql.ColumnRef) ([]int, error) {
	if slots := slotsOf(ref.Name); slots != nil {
		return slots, nil
	}
	i, err := s.resolve(ref.Table, ref.Name)
	if err != nil {
		return nil, err
	}
	if ref.Table == "" {
		return s.mergedSlots(i), nil
	}
	return []int{i}, nil
}

// column returns the column that a reference is, or -1 if it is none of the
// query's or stands for the first value of several.
func (s *scope) column(ref *sql.ColumnRef) int {
	if slots, err := s.slotsFor(ref); err == nil && len(slots) == 1 {
		return slots[0]
	}
	return -1
}

// read returns the evaluator of a column reference; row yields the row it
// reads from.
func (s *scope) read(tbl, name string, row func(e *env) ([]any, error)) (evalFn, error) {
	i, err := s.resolve(tbl, name)
	if err != nil {
		return nil, err
	}
	slots := slotsOf(name)
	if slots == nil && tbl == "" {
		slots = s.merged[i]
	}
	if slots != nil {
		s.markUsed(slots...)
		return func(e *env) (any, error) {
			r, err := row(e)
			if err != nil {
				return nil, err
			}
			for _, i := range slots {
				if r[i] != nil {
					return r[i], nil
				}
			}
			return nil, nil
		}, nil
	}
	return func(e *env) (any, error) {
		r, err := row(e)
		if err != nil {
			return nil, err
		}
		return r[i], nil
	}, nil
}

// outerCtx is the enclosing query of a subquery: its scope, and the row it
// is currently evaluating (set each time the subquery runs).
type outerCtx struct {
	sc   *scope
	cur  *env
	used bool // the subquery references this scope (it is correlated)
	// c compiles expressions at the place of the subquery (nil: a trigger).
	c    *compiler
	aggs map[*sql.Func]evalFn // aggregates of this query inside the subquery
}

// mark notes that a subquery of scope s refers to the enclosing query o.
func (s *scope) markOuter(o *outerCtx) {
	for q := s.outer; q != nil; q = q.sc.outer {
		q.used = true
		if q == o {
			return
		}
	}
}

// resolveOuter finds a column in the enclosing queries and returns an
// evaluator reading it from the outer row being processed.
func (s *scope) resolveOuter(tbl, name string) (evalFn, bool) {
	for o := s.outer; o != nil && o.sc != nil; o = o.sc.outer {
		o := o
		f, err := o.sc.read(tbl, name, func(*env) ([]any, error) {
			if o.cur == nil {
				return nil, errOuterRow
			}
			return o.cur.row, nil
		})
		if err != nil && tbl == "" && o.c != nil {
			if alias, ok := o.c.aliases[strings.ToLower(name)]; ok {
				at := *o.c
				at.aliases = nil
				if f, err = at.compile(alias); err == nil {
					f = o.eval(f)
				}
			}
		}
		if err == nil {
			s.markOuter(o)
			return f, true
		}
	}
	return nil, false
}

// eval evaluates f, compiled in the enclosing query, for its current row.
func (o *outerCtx) eval(f evalFn) evalFn {
	return func(*env) (any, error) {
		if o.cur == nil {
			return nil, errOuterRow
		}
		return f(o.cur)
	}
}

// isOuter reports whether a column reference belongs to an enclosing query.
func (s *scope) isOuter(tbl, name string) bool {
	for o := s.outer; o != nil && o.sc != nil; o = o.sc.outer {
		if _, err := o.sc.resolve(tbl, name); err == nil {
			return true
		}
		if tbl == "" && o.c != nil && o.c.aliases[strings.ToLower(name)] != nil {
			return true
		}
	}
	return false
}

// has reports whether there is a column with exactly this name.
func (s *scope) has(tbl, name string) bool {
	for _, c := range s.cols {
		if c.name == name && (tbl == "" || c.table == tbl) {
			return true
		}
	}
	return false
}

func (s *scope) resolve(tbl, name string) (int, error) {
	if slots := slotsOf(name); slots != nil {
		s.markUsed(slots...)
		return slots[0], nil
	}
	tbl, name = strings.ToLower(tbl), strings.ToLower(name)
	found := -1
	if name == "_rowid_" || name == "oid" { // other names of the rowid
		if !s.has(tbl, name) {
			name = "rowid"
		}
	}
	for pass := 0; pass < 2 && found < 0; pass++ {
		for i, c := range s.cols {
			if c.hidden != (pass == 1) || c.name != name || (tbl != "" && c.table != tbl) || c.merged && tbl == "" {
				continue
			}
			if found >= 0 {
				return 0, fmt.Errorf("bangdb: ambiguous column name %q", name)
			}
			found = i
		}
	}
	if found < 0 {
		if tbl != "" {
			return 0, fmt.Errorf("bangdb: no such column: %s.%s", tbl, name)
		}
		return 0, fmt.Errorf("bangdb: no such column: %s", name)
	}
	s.markUsed(found)
	return found, nil
}

type compiler struct {
	x       *execCtx // needed to plan subqueries; nil where they are not allowed
	sc      *scope
	aggs    *[]*aggSpec         // nil where aggregate functions are not allowed
	group   *grouping           // the GROUP BY clause, in expressions computed for its groups
	wins    *[]*winSpec         // nil where window functions are not allowed
	aliases map[string]sql.Expr // SELECT aliases usable in WHERE / HAVING / ORDER BY
}

// hasAggregate reports whether e contains an aggregate call.
func hasAggregate(e sql.Expr) bool { return (*execCtx)(nil).hasAggregate(e) }

// hasAggregate also knows the application's aggregate functions.
func (x *execCtx) hasAggregate(e sql.Expr) bool {
	found := false
	walk(e, func(n sql.Expr) {
		if f, ok := n.(*sql.Func); ok && !found {
			found = isAggregateCall(f)
			if !found && f.Over == nil && x != nil && x.funcs != nil {
				_, found = x.funcs.aggregate(f.Name)
			}
		}
	})
	return found
}

func walk(e sql.Expr, fn func(sql.Expr)) {
	if e == nil {
		return
	}
	fn(e)
	switch x := e.(type) {
	case *sql.Unary:
		walk(x.X, fn)
	case *sql.Binary:
		walk(x.L, fn)
		walk(x.R, fn)
	case *sql.IsNull:
		walk(x.X, fn)
	case *sql.In:
		walk(x.X, fn)
		for _, a := range x.List {
			walk(a, fn)
		}
	case *sql.Between:
		walk(x.X, fn)
		walk(x.Lo, fn)
		walk(x.Hi, fn)
	case *sql.Like:
		walk(x.X, fn)
		walk(x.Pattern, fn)
		walk(x.Escape, fn)
	case *sql.IsTrue:
		walk(x.X, fn)
	case *sql.Row:
		for _, a := range x.Items {
			walk(a, fn)
		}
	case *sql.Func:
		for _, a := range x.Args {
			walk(a, fn)
		}
		for _, o := range x.OrderBy {
			walk(o.Expr, fn)
		}
		walk(x.Filter, fn)
		if x.Over != nil {
			for _, p := range x.Over.PartitionBy {
				walk(p, fn)
			}
			for _, o := range x.Over.OrderBy {
				walk(o.Expr, fn)
			}
			if f := x.Over.Frame; f != nil {
				walk(f.Start.N, fn)
				walk(f.End.N, fn)
			}
		}
	case *sql.Collate:
		walk(x.X, fn)
	case *sql.Case:
		walk(x.Operand, fn)
		for _, w := range x.Whens {
			walk(w.Cond, fn)
			walk(w.Result, fn)
		}
		walk(x.Else, fn)
	}
}

func (c *compiler) compile(e sql.Expr) (evalFn, error) {
	if f := c.group.key(e); f != nil {
		return f, nil
	}
	switch x := e.(type) {
	case *sql.Literal:
		v := x.Value
		return func(*env) (any, error) { return v, nil }, nil
	case *sql.Param:
		i := x.Index
		return func(e *env) (any, error) {
			if i >= len(e.args) {
				return nil, fmt.Errorf("bangdb: missing argument for parameter %d", i+1)
			}
			return e.args[i], nil
		}, nil
	case *sql.ColumnRef:
		if c.sc == nil {
			return nil, fmt.Errorf("bangdb: no such column: %s", x.Name)
		}
		i, err := c.sc.resolve(x.Table, x.Name)
		if err != nil {
			if alias, ok := c.aliases[strings.ToLower(x.Name)]; ok && x.Table == "" {
				// Prevent infinite recursion on self-referencing aliases.
				inner := *c
				inner.aliases = nil
				return inner.compile(alias)
			}
			if f, ok := c.sc.resolveOuter(x.Table, x.Name); ok {
				return f, nil
			}
			return nil, err
		}
		if x.Table == "" && (c.sc.merged != nil || slotsOf(x.Name) != nil) {
			return c.sc.read("", x.Name, func(e *env) ([]any, error) { return e.row, nil })
		}
		return func(e *env) (any, error) { return e.row[i], nil }, nil
	case *sql.Unary:
		inner, err := c.compile(x.X)
		if err != nil {
			return nil, err
		}
		switch x.Op {
		case "~":
			return func(e *env) (any, error) {
				v, err := inner(e)
				if err != nil || v == nil {
					return nil, err
				}
				n, err := toInteger(v)
				return ^n, err
			}, nil
		case "NOT":
			return func(e *env) (any, error) {
				v, err := inner(e)
				if err != nil || v == nil {
					return nil, err
				}
				b, _ := value.Truthy(v)
				return boolVal(!b), nil
			}, nil
		case "-":
			return func(e *env) (any, error) {
				v, err := inner(e)
				if err != nil {
					return nil, err
				}
				return arith("-", int64(0), v)
			}, nil
		}
		return inner, nil
	case *sql.Binary:
		return c.compileBinary(x)
	case *sql.IsNull:
		inner, err := c.compile(x.X)
		if err != nil {
			return nil, err
		}
		not := x.Not
		return func(e *env) (any, error) {
			v, err := inner(e)
			if err != nil {
				return nil, err
			}
			return boolVal((v == nil) != not), nil
		}, nil
	case *sql.IsTrue:
		inner, err := c.compile(x.X)
		if err != nil {
			return nil, err
		}
		want, not := x.Want, x.Not
		return func(e *env) (any, error) {
			v, err := inner(e)
			if err != nil {
				return nil, err
			}
			b, known := value.Truthy(v)
			return boolVal((known && b == want) != not), nil
		}, nil
	case *sql.Row:
		return nil, errors.New("bangdb: row value misused")
	case *sql.In:
		return c.compileIn(x)
	case *sql.Between:
		return c.compileBetween(x)
	case *sql.Collate:
		return c.compile(x.X) // collations only matter where values are compared
	case *sql.Subquery:
		return c.compileScalarSubquery(x)
	case *sql.Exists:
		return c.compileExists(x)
	case *sql.Like:
		return c.compileLike(x)
	case *sql.Func:
		return c.compileFunc(x)
	case *sql.Case:
		return c.compileCase(x)
	}
	return nil, fmt.Errorf("bangdb: unsupported expression %T", e)
}

func (c *compiler) compileList(list []sql.Expr) ([]evalFn, error) {
	out := make([]evalFn, len(list))
	for i, a := range list {
		f, err := c.compile(a)
		if err != nil {
			return nil, err
		}
		out[i] = f
	}
	return out, nil
}

func boolVal(b bool) any {
	if b {
		return int64(1)
	}
	return int64(0)
}

func (c *compiler) compileBinary(x *sql.Binary) (evalFn, error) {
	if isComparison(x.Op) {
		return c.compileComparison(x)
	}
	l, err := c.compile(x.L)
	if err != nil {
		return nil, err
	}
	r, err := c.compile(x.R)
	if err != nil {
		return nil, err
	}
	op := x.Op
	switch op {
	case "AND", "OR":
		isAnd := op == "AND"
		return func(e *env) (any, error) {
			lv, err := l(e)
			if err != nil {
				return nil, err
			}
			lb, lok := value.Truthy(lv)
			if lok && lb != isAnd { // FALSE AND x, TRUE OR x
				return boolVal(lb), nil
			}
			rv, err := r(e)
			if err != nil {
				return nil, err
			}
			rb, rok := value.Truthy(rv)
			if rok && rb != isAnd {
				return boolVal(rb), nil
			}
			if !lok || !rok {
				return nil, nil
			}
			return boolVal(isAnd), nil
		}, nil
	case "&", "|", "<<", ">>":
		return func(e *env) (any, error) {
			lv, err := l(e)
			if err != nil {
				return nil, err
			}
			rv, err := r(e)
			if err != nil || lv == nil || rv == nil {
				return nil, err
			}
			a, err := toInteger(lv)
			if err != nil {
				return nil, err
			}
			b, err := toInteger(rv)
			if err != nil {
				return nil, err
			}
			return bitOp(op, a, b), nil
		}, nil
	case "->", "->>":
		asJSON := op == "->"
		return func(e *env) (any, error) {
			lv, err := l(e)
			if err != nil {
				return nil, err
			}
			rv, err := r(e)
			if err != nil {
				return nil, err
			}
			return jsonArrow(lv, rv, asJSON)
		}, nil
	case "||":
		return func(e *env) (any, error) {
			lv, err := l(e)
			if err != nil {
				return nil, err
			}
			rv, err := r(e)
			if err != nil || lv == nil || rv == nil {
				return nil, err
			}
			return value.ToString(lv) + value.ToString(rv), nil
		}, nil
	}
	return func(e *env) (any, error) {
		lv, err := l(e)
		if err != nil {
			return nil, err
		}
		rv, err := r(e)
		if err != nil {
			return nil, err
		}
		return arith(op, lv, rv)
	}, nil
}

func toNumber(v any) (any, error) {
	switch x := v.(type) {
	case int64, float64, value.Decimal:
		return x, nil
	case string:
		if n, ok := value.ParseNumber(x); ok {
			return n, nil
		}
	}
	return nil, fmt.Errorf("bangdb: cannot use %s value %q in arithmetic", value.TypeOf(v), value.Format(v))
}

// toInteger converts an operand of a bit operator.
func toInteger(v any) (int64, error) {
	n, err := toNumber(v)
	if err != nil {
		return 0, err
	}
	if i, ok := n.(int64); ok {
		return i, nil
	}
	return value.FloatToInt(toFloat(n)), nil
}

// bitOp computes a op b. A negative shift shifts the other way, and >> keeps
// the sign, as in SQLite.
func bitOp(op string, a, b int64) int64 {
	switch op {
	case "&":
		return a & b
	case "|":
		return a | b
	}
	left := op == "<<"
	if b < 0 {
		left = !left
		if b == math.MinInt64 {
			b++
		}
		b = -b
	}
	if left {
		return a << uint64(b) // 0 from 64 on
	}
	return a >> uint64(b)
}

// realResult is the value of a floating-point result: not-a-number is NULL.
func realResult(f float64) any {
	if math.IsNaN(f) {
		return nil
	}
	return f
}

func arith(op string, a, b any) (any, error) {
	if a == nil || b == nil {
		return nil, nil
	}
	a, err := toNumber(a)
	if err != nil {
		return nil, err
	}
	b, err = toNumber(b)
	if err != nil {
		return nil, err
	}
	// Decimals stay exact with decimals, integers and (short) floats.
	_, aDec := a.(value.Decimal)
	_, bDec := b.(value.Decimal)
	_, aF := a.(float64)
	_, bF := b.(float64)
	if aDec || bDec {
		// A float operand is taken at its shortest decimal form, so that
		// "amount * 1.5" stays exact; if that does not fit, compute in
		// floating point.
		da, okA := value.ToDecimal(a)
		db, okB := value.ToDecimal(b)
		if okA && okB {
			r, ok, err := value.DecimalOp(op, da, db)
			if err == nil {
				if !ok {
					return nil, nil // division by zero
				}
				return r, nil
			}
			if !aF && !bF {
				return nil, err
			}
		}
	}
	ai, aInt := a.(int64)
	bi, bInt := b.(int64)
	if aInt && bInt {
		switch op {
		case "+":
			s := ai + bi
			if (s > ai) == (bi > 0) {
				return s, nil
			}
		case "-":
			s := ai - bi
			if (s < ai) == (bi > 0) {
				return s, nil
			}
		case "*":
			if ai == 0 || bi == 0 {
				return int64(0), nil
			}
			s := ai * bi
			if s/bi == ai && !(ai == -1 && bi == math.MinInt64) && !(bi == -1 && ai == math.MinInt64) {
				return s, nil
			}
		case "/":
			if bi == 0 {
				return nil, nil
			}
			if !(ai == math.MinInt64 && bi == -1) {
				return ai / bi, nil
			}
		case "%":
			if bi == 0 {
				return nil, nil
			}
			if bi == -1 {
				return int64(0), nil
			}
			return ai % bi, nil
		}
		// integer overflow: fall through to floating point
	}
	af, bf := toFloat(a), toFloat(b)
	switch op {
	case "+":
		return realResult(af + bf), nil
	case "-":
		return realResult(af - bf), nil
	case "*":
		return realResult(af * bf), nil
	case "/":
		if bf == 0 {
			return nil, nil
		}
		return realResult(af / bf), nil
	case "%":
		if bf == 0 {
			return nil, nil
		}
		return realResult(math.Mod(af, bf)), nil
	}
	return nil, fmt.Errorf("bangdb: unknown operator %s", op)
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case int64:
		return float64(x)
	case float64:
		return x
	case value.Decimal:
		return x.Float64()
	}
	return 0
}

// foldASCII folds case for LIKE (Unicode-aware despite its name: ASCII
// takes a fast path).
func foldASCII(r rune) rune {
	if r >= 'A' && r <= 'Z' {
		return r + 32
	}
	if r < 0x80 {
		return r
	}
	return unicode.ToLower(r)
}

// collationFold returns the text folding of a collation (nil = binary).
func collationFold(name string) func(string) string {
	switch name {
	case "NOCASE":
		return strings.ToLower
	case "RTRIM":
		return func(s string) string { return strings.TrimRight(s, " ") }
	}
	return nil
}

// foldValue applies a collation to a text value.
func foldValue(v any, coll string) any {
	if s, ok := v.(string); ok {
		if f := collationFold(coll); f != nil {
			return f(s)
		}
	}
	return v
}

func withCollation(fn evalFn, coll string) evalFn {
	if collationFold(coll) == nil {
		return fn
	}
	return func(e *env) (any, error) {
		v, err := fn(e)
		return foldValue(v, coll), err
	}
}

// collationOf returns the collation that decides how an expression compares:
// that of an explicit COLLATE in it, or of the column it refers to (BINARY
// for one without a COLLATE). It is "" for row ids and other expressions,
// which leave the choice to what they are compared with.
func (c *compiler) collationOf(e sql.Expr) string {
	if coll := explicitCollation(e); coll != "" {
		return coll
	}
	for {
		switch x := e.(type) {
		case *sql.ColumnRef:
			if col := c.lookup(x); col != nil && !col.rowid {
				if col.coll == "" {
					return "BINARY"
				}
				return col.coll
			}
		case *sql.Unary:
			if x.Op == "+" {
				e = x.X
				continue
			}
		case *sql.Func:
			if x.Name == "CAST" {
				e = x.Args[0]
				continue
			}
		}
		return ""
	}
}

// explicitCollation returns the collation of the first COLLATE operator in e
// that applies to its value.
func explicitCollation(e sql.Expr) string {
	switch x := e.(type) {
	case *sql.Collate:
		return x.Name
	case *sql.Unary:
		return explicitCollation(x.X)
	case *sql.Binary:
		if coll := explicitCollation(x.L); coll != "" {
			return coll
		}
		return explicitCollation(x.R)
	case *sql.Func:
		if x.Name == "CAST" {
			return explicitCollation(x.Args[0])
		}
	}
	return ""
}

// lookup returns the column that ref refers to, here or in an enclosing
// query, or nil.
func (c *compiler) lookup(ref *sql.ColumnRef) *scopeCol {
	if c.sc == nil {
		return nil
	}
	for sc := c.sc; ; sc = sc.outer.sc {
		if i, err := sc.resolve(ref.Table, ref.Name); err == nil {
			return &sc.cols[i]
		}
		if sc.outer == nil || sc.outer.sc == nil {
			return nil
		}
		if q := sc.outer.c; q != nil && ref.Table == "" {
			if _, err := sc.outer.sc.resolve("", ref.Name); err != nil {
				if col, ok := q.aliases[strings.ToLower(ref.Name)].(*sql.ColumnRef); ok {
					return (&compiler{sc: q.sc}).lookup(col)
				}
			}
		}
	}
}

// comparisonCollation follows SQLite: an explicit COLLATE on the left, then
// on the right, then the left column's collation, then the right's.
func (c *compiler) comparisonCollation(l, r sql.Expr) string {
	for _, e := range []sql.Expr{l, r} {
		if coll := explicitCollation(e); coll != "" {
			return coll
		}
	}
	if coll := c.collationOf(l); coll != "" {
		return coll
	}
	return c.collationOf(r)
}

func (c *compiler) compileCase(x *sql.Case) (evalFn, error) {
	var operand evalFn
	var err error
	if x.Operand != nil {
		if operand, err = c.compile(x.Operand); err != nil {
			return nil, err
		}
	}
	conds := make([]evalFn, len(x.Whens))
	type convs struct{ l, r conv }
	conv := make([]convs, len(x.Whens)) // CASE x WHEN y compares like x = y
	results := make([]evalFn, len(x.Whens))
	for i, w := range x.Whens {
		if conds[i], err = c.compile(w.Cond); err != nil {
			return nil, err
		}
		if results[i], err = c.compile(w.Result); err != nil {
			return nil, err
		}
		if operand != nil {
			conv[i].l, conv[i].r = c.comparison(x.Operand, w.Cond)
		}
	}
	var elseFn evalFn
	if x.Else != nil {
		if elseFn, err = c.compile(x.Else); err != nil {
			return nil, err
		}
	}
	return func(e *env) (any, error) {
		var opv any
		if operand != nil {
			var err error
			if opv, err = operand(e); err != nil {
				return nil, err
			}
		}
		for i, cond := range conds {
			cv, err := cond(e)
			if err != nil {
				return nil, err
			}
			var hit bool
			if operand != nil {
				hit = opv != nil && cv != nil && value.Compare(conv[i].l.of(opv), conv[i].r.of(cv)) == 0
			} else {
				hit, _ = value.Truthy(cv)
			}
			if hit {
				return results[i](e)
			}
		}
		if elseFn != nil {
			return elseFn(e)
		}
		return nil, nil
	}, nil
}

func (c *compiler) compileFunc(f *sql.Func) (evalFn, error) {
	if f.Name == "GROUPING" && f.Over == nil {
		return c.compileGrouping(f)
	}
	if f.Name == "RAISE" {
		return c.compileRaise(f)
	}
	if f.Over != nil {
		return c.compileWindow(f)
	}
	if isWindowOnly(f.Name) {
		return nil, fmt.Errorf("bangdb: %s() requires an OVER clause", f.Name)
	}
	if isAggregateCall(f) || !isAggregateName(f.Name) && c.isAggregate(f.Name) {
		return c.compileAggregate(f)
	}
	switch {
	case f.Star:
		return nil, fmt.Errorf("bangdb: %s(*) is not supported", f.Name)
	case f.Distinct, f.OrderBy != nil:
		return nil, fmt.Errorf("bangdb: DISTINCT and ORDER BY are only allowed in aggregate functions, not in %s()", f.Name)
	case f.Filter != nil:
		return nil, fmt.Errorf("bangdb: FILTER is only allowed on aggregate functions, not on %s()", f.Name)
	}
	if special := contextFuncs[f.Name]; special != nil {
		return special(c, f)
	}
	args, err := c.compileList(f.Args)
	if err != nil {
		return nil, err
	}
	for i, a := range f.Args {
		if jsonValueArg(f.Name, i) && jsonProducing(a) {
			args[i] = asJSONText(args[i])
		}
	}
	impl, ok := scalarFuncs[f.Name]
	if !ok && c.x != nil && c.x.funcs != nil {
		impl, ok = c.x.funcs.scalar(f.Name)
	}
	if !ok {
		return nil, fmt.Errorf("bangdb: no such function: %s", f.Name)
	}
	if impl.minArgs >= 0 && len(args) < impl.minArgs || impl.maxArgs >= 0 && len(args) > impl.maxArgs {
		return nil, fmt.Errorf("bangdb: wrong number of arguments to %s()", f.Name)
	}
	if impl.lazy != nil {
		return impl.lazy(args), nil
	}
	fn := impl.fn
	return func(e *env) (any, error) {
		vals := make([]any, len(args))
		for i, a := range args {
			v, err := a(e)
			if err != nil {
				return nil, err
			}
			vals[i] = v
		}
		return fn(vals)
	}, nil
}

type scalarFunc struct {
	minArgs, maxArgs int
	fn               func(args []any) (any, error)
	lazy             func(args []evalFn) evalFn // for short-circuit functions
}

var scalarFuncs = map[string]scalarFunc{
	"LOWER":     {1, 1, strFunc(strings.ToLower), nil},
	"UPPER":     {1, 1, strFunc(strings.ToUpper), nil},
	"TRIM":      {1, 2, trimFunc(strings.TrimSpace, strings.Trim), nil},
	"LTRIM":     {1, 2, trimFunc(func(s string) string { return strings.TrimLeft(s, " \t\r\n") }, strings.TrimLeft), nil},
	"RTRIM":     {1, 2, trimFunc(func(s string) string { return strings.TrimRight(s, " \t\r\n") }, strings.TrimRight), nil},
	"LENGTH":    {1, 1, fnLength, nil},
	"ABS":       {1, 1, fnAbs, nil},
	"ROUND":     {1, 2, fnRound, nil},
	"TYPEOF":    {1, 1, func(a []any) (any, error) { return strings.ToLower(value.TypeOf(a[0])), nil }, nil},
	"SUBSTR":    {2, 3, fnSubstr, nil},
	"SUBSTRING": {2, 3, fnSubstr, nil},
	"REPLACE": {3, 3, func(a []any) (any, error) {
		if a[0] == nil || a[1] == nil || a[2] == nil {
			return nil, nil
		}
		if value.ToString(a[1]) == "" { // nothing to replace
			return value.ToString(a[0]), nil
		}
		return strings.ReplaceAll(value.ToString(a[0]), value.ToString(a[1]), value.ToString(a[2])), nil
	}, nil},
	"INSTR": {2, 2, func(a []any) (any, error) {
		if a[0] == nil || a[1] == nil {
			return nil, nil
		}
		i := strings.Index(value.ToString(a[0]), value.ToString(a[1]))
		if i < 0 {
			return int64(0), nil
		}
		return int64(utf8.RuneCountInString(value.ToString(a[0])[:i]) + 1), nil
	}, nil},
	"COALESCE": {1, -1, nil, coalesce},
	"IFNULL":   {2, 2, nil, coalesce},
	"CAST":     {2, 2, fnCast, nil},
}

func coalesce(args []evalFn) evalFn {
	return func(e *env) (any, error) {
		for _, a := range args {
			v, err := a(e)
			if err != nil || v != nil {
				return v, err
			}
		}
		return nil, nil
	}
}

// trimFunc is trim(s) by one and trim(s, characters) by chars.
func trimFunc(one func(string) string, chars func(s, set string) string) func([]any) (any, error) {
	return func(a []any) (any, error) {
		if a[0] == nil || len(a) == 2 && a[1] == nil {
			return nil, nil
		}
		if len(a) == 2 {
			return chars(value.ToString(a[0]), value.ToString(a[1])), nil
		}
		return one(value.ToString(a[0])), nil
	}
}

func strFunc(f func(string) string) func([]any) (any, error) {
	return func(a []any) (any, error) {
		if a[0] == nil {
			return nil, nil
		}
		return f(value.ToString(a[0])), nil
	}
}

func fnLength(a []any) (any, error) {
	switch x := a[0].(type) {
	case nil:
		return nil, nil
	case []byte:
		return int64(len(x)), nil
	default:
		return int64(utf8.RuneCountInString(value.ToString(x))), nil
	}
}

func fnAbs(a []any) (any, error) {
	switch x := a[0].(type) {
	case nil:
		return nil, nil
	case int64:
		if x == math.MinInt64 {
			return nil, fmt.Errorf("bangdb: integer overflow in ABS()")
		}
		if x < 0 {
			return -x, nil
		}
		return x, nil
	case float64:
		return math.Abs(x), nil
	case value.Decimal:
		if x.Unscaled < 0 {
			x.Unscaled = -x.Unscaled
		}
		return x, nil
	}
	n, err := toNumber(a[0])
	if err != nil {
		return nil, err
	}
	return fnAbs([]any{n})
}

func fnRound(a []any) (any, error) {
	if a[0] == nil {
		return nil, nil
	}
	n, err := toNumber(a[0])
	if err != nil {
		return nil, err
	}
	digits := int64(0)
	if len(a) > 1 {
		if a[1] == nil {
			return nil, nil
		}
		if digits, err = toInteger(a[1]); err != nil {
			return nil, err
		}
	}
	if dv, ok := n.(value.Decimal); ok {
		return dv.Rescale(int(max(0, min(digits, value.MaxDecimalScale))))
	}
	return roundReal(toFloat(n), digits) + 0, nil // + 0 turns -0.0 into 0.0
}

// fnSubstr is substr(s, start [, length]) with SQLite's rules: positions
// count from 1, a negative start from the end, and a negative length takes
// the characters before start. A BLOB is cut by bytes.
func fnSubstr(a []any) (any, error) {
	if a[0] == nil || a[1] == nil || len(a) > 2 && a[2] == nil {
		return nil, nil
	}
	blob, isBlob := a[0].([]byte)
	var r []rune
	n := int64(len(blob))
	if !isBlob {
		r = []rune(value.ToString(a[0]))
		n = int64(len(r))
	}
	start, err := toInteger(a[1])
	if err != nil {
		return nil, err
	}
	length := int64(math.MaxInt64)
	if len(a) > 2 {
		if length, err = toInteger(a[2]); err != nil {
			return nil, err
		}
	}
	// Offsets fit easily once they are clamped to the string.
	const far = 1 << 40
	start, length = max(-far, min(start, far)), max(-far, min(length, far))
	before := length < 0
	if before {
		length = -length
	}
	switch {
	case start < 0:
		if start += n; start < 0 { // the part in front of the string counts
			length = max(0, length+start)
			start = 0
		}
	case start > 0:
		start--
	case length > 0 && !before: // position 0 is in front of the first
		length--
	}
	if before {
		if start -= length; start < 0 {
			length = max(0, length+start)
			start = 0
		}
	}
	from := min(start, n)
	to := min(from+length, n)
	if isBlob {
		return append([]byte{}, blob[from:to]...), nil
	}
	return string(r[from:to]), nil
}

// castNumeric is CAST(v AS NUMERIC): numbers stay as they are, text becomes
// an integer if that is exact.
func castNumeric(v any) any {
	if b, ok := v.([]byte); ok {
		v = string(b)
	}
	s, ok := v.(string)
	if !ok {
		return v
	}
	n := value.NumberPrefix(s)
	if f, ok := n.(float64); ok && f == math.Trunc(f) && math.Abs(f) < 1<<53 {
		return int64(f)
	}
	return n
}

func fnCast(a []any) (any, error) {
	if a[0] == nil {
		return nil, nil
	}
	t := value.ParseType(a[1].(string))
	if _, _, ok := value.DecimalSpec(t); ok {
		v := a[0]
		if b, isB := v.([]byte); isB {
			v = string(b)
		}
		return value.Coerce(v, t)
	}
	switch t {
	case value.Integer:
		switch x := a[0].(type) {
		case float64:
			return value.FloatToInt(x), nil
		case value.Decimal:
			return x.Unscaled / pow10i(x.Scale), nil // truncates, as for reals
		case string:
			return value.IntegerPrefix(x), nil
		case []byte:
			return fnCast([]any{string(x), a[1]})
		}
		return a[0], nil
	case value.Real:
		if name := strings.ToUpper(a[1].(string)); !strings.Contains(name, "REAL") && !strings.Contains(name, "FLOA") && !strings.Contains(name, "DOUB") {
			return castNumeric(a[0]), nil
		}
		switch x := a[0].(type) {
		case string:
			return toFloat(value.NumberPrefix(x)), nil
		case []byte:
			return toFloat(value.NumberPrefix(string(x))), nil
		}
		return toFloat(a[0]), nil
	case value.Text:
		if b, ok := a[0].([]byte); ok {
			return string(b), nil
		}
		return value.ToString(a[0]), nil
	case value.Blob:
		if b, ok := a[0].([]byte); ok {
			return b, nil
		}
		return []byte(value.ToString(a[0])), nil
	}
	return a[0], nil
}

func pow10i(n uint8) int64 {
	p := int64(1)
	for ; n > 0; n-- {
		p *= 10
	}
	return p
}
