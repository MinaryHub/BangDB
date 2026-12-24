package engine

import (
	"errors"
	"fmt"
	"regexp"
	"sync"
	"unicode/utf8"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/value"
)

// This file compiles comparisons: = < IS IN BETWEEN LIKE and their row
// value forms.
//
// Values of different types order as NULL < numbers < text < BLOB, so a
// number never equals text. As in SQLite, the type of a column decides first
// how the other side is read: next to a numeric column, numeric text counts
// as its number (WHERE id = '5'), and next to a text column a number counts
// as its text.

// conv converts an operand before it is compared (nil: as it is).
type conv func(any) any

func (f conv) of(v any) any {
	if f == nil {
		return v
	}
	return f(v)
}

// then returns f followed by g.
func (f conv) then(g conv) conv {
	if f == nil {
		return g
	}
	if g == nil {
		return f
	}
	return func(v any) any { return g(f(v)) }
}

// apply returns fn, the evaluator of e, with the conversion applied; a
// literal is converted once.
func (f conv) apply(e sql.Expr, fn evalFn) evalFn {
	if f == nil {
		return fn
	}
	if lit, ok := e.(*sql.Literal); ok {
		v := f(lit.Value)
		return func(*env) (any, error) { return v, nil }
	}
	return func(e *env) (any, error) {
		v, err := fn(e)
		return f(v), err
	}
}

func collationConv(coll string) conv {
	if collationFold(coll) == nil {
		return nil
	}
	return func(v any) any { return foldValue(v, coll) }
}

// affinityConv returns the conversions of the two sides of a comparison. A
// column without a type (BlobAffinity) is compared with text as it is, while
// an expression takes the text column's affinity.
func affinityConv(l, r value.Affinity) (cl, cr conv) {
	switch {
	case l == value.NumericAffinity && r != value.NumericAffinity:
		return nil, value.ToNumeric
	case r == value.NumericAffinity && l != value.NumericAffinity:
		return value.ToNumeric, nil
	case l == value.TextAffinity && r == value.NoAffinity:
		return nil, value.ToText
	case r == value.TextAffinity && l == value.NoAffinity:
		return value.ToText, nil
	}
	return nil, nil
}

// affinityOf returns the affinity of an expression: that of a column or a
// CAST, none for anything else.
func (c *compiler) affinityOf(e sql.Expr) value.Affinity {
	switch x := e.(type) {
	case *sql.Collate:
		return c.affinityOf(x.X)
	case *sql.ColumnRef:
		if col := c.lookup(x); col != nil {
			return value.AffinityOf(col.typ)
		}
	case *sql.Func:
		if x.Name == "CAST" {
			if name, ok := x.Args[1].(*sql.Literal).Value.(string); ok {
				return value.AffinityOf(value.ParseType(name))
			}
		}
	}
	return value.NoAffinity
}

// comparison returns the conversions to apply to l and r before their values
// are compared: type affinity, then the collation.
func (c *compiler) comparison(l, r sql.Expr) (cl, cr conv) {
	cl, cr = affinityConv(c.affinityOf(l), c.affinityOf(r))
	if fold := collationConv(c.comparisonCollation(l, r)); fold != nil {
		cl, cr = cl.then(fold), cr.then(fold)
	}
	return cl, cr
}

// operands compiles the two sides of a comparison, conversions included.
func (c *compiler) operands(l, r sql.Expr) (lf, rf evalFn, err error) {
	if lf, err = c.compile(l); err != nil {
		return nil, nil, err
	}
	if rf, err = c.compile(r); err != nil {
		return nil, nil, err
	}
	cl, cr := c.comparison(l, r)
	return cl.apply(l, lf), cr.apply(r, rf), nil
}

func isComparison(op string) bool {
	switch op {
	case "=", "!=", "<", "<=", ">", ">=", "IS", "IS NOT":
		return true
	}
	return false
}

// rowPair splits a comparison of row values into its parts; n is 0 if
// neither side is a row value.
func rowPair(l, r sql.Expr) (ls, rs []sql.Expr, n int, err error) {
	if x, ok := l.(*sql.Row); ok {
		n = len(x.Items)
	} else if x, ok := r.(*sql.Row); ok {
		n = len(x.Items)
	} else {
		return nil, nil, 0, nil
	}
	ls, rs = sql.RowItems(l, n), sql.RowItems(r, n)
	if ls == nil || rs == nil {
		return nil, nil, n, errors.New("bangdb: row values of different sizes are compared")
	}
	return ls, rs, n, nil
}

func (c *compiler) compileComparison(x *sql.Binary) (evalFn, error) {
	ls, rs, n, err := rowPair(x.L, x.R)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		return c.compileRowComparison(x.Op, ls, rs)
	}
	l, r, err := c.operands(x.L, x.R)
	if err != nil {
		return nil, err
	}
	op := x.Op
	if op == "IS" || op == "IS NOT" {
		not := op == "IS NOT"
		return func(e *env) (any, error) {
			lv, err := l(e)
			if err != nil {
				return nil, err
			}
			rv, err := r(e)
			if err != nil {
				return nil, err
			}
			return boolVal((value.Compare(lv, rv) == 0) != not), nil
		}, nil
	}
	return func(e *env) (any, error) {
		lv, err := l(e)
		if err != nil {
			return nil, err
		}
		rv, err := r(e)
		if err != nil || lv == nil || rv == nil {
			return nil, err
		}
		return boolVal(satisfies(op, value.Compare(lv, rv))), nil
	}, nil
}

// satisfies reports whether a comparison result (<0, 0, >0) fulfils op.
func satisfies(op string, c int) bool {
	switch op {
	case "=":
		return c == 0
	case "!=":
		return c != 0
	case "<":
		return c < 0
	case "<=":
		return c <= 0
	case ">":
		return c > 0
	}
	return c >= 0
}

// compileRowComparison compiles (l1, l2, ...) op (r1, r2, ...).
func (c *compiler) compileRowComparison(op string, ls, rs []sql.Expr) (evalFn, error) {
	n := len(ls)
	lf, rf := make([]evalFn, n), make([]evalFn, n)
	for i := range ls {
		var err error
		if lf[i], rf[i], err = c.operands(ls[i], rs[i]); err != nil {
			return nil, err
		}
	}
	return func(e *env) (any, error) {
		sawNull := false
		for i := range lf {
			lv, err := lf[i](e)
			if err != nil {
				return nil, err
			}
			rv, err := rf[i](e)
			if err != nil {
				return nil, err
			}
			switch op {
			case "IS", "IS NOT":
				if value.Compare(lv, rv) != 0 {
					return boolVal(op == "IS NOT"), nil
				}
			case "=", "!=":
				if lv == nil || rv == nil {
					sawNull = true
				} else if value.Compare(lv, rv) != 0 {
					return boolVal(op == "!="), nil
				}
			default: // the first pair that differs decides
				if lv == nil || rv == nil {
					return nil, nil
				}
				if d := value.Compare(lv, rv); d != 0 {
					return boolVal(satisfies(op, d)), nil
				}
			}
		}
		if sawNull {
			return nil, nil
		}
		return boolVal(op == "IS" || op != "IS NOT" && satisfies(op, 0)), nil
	}, nil
}

func (c *compiler) compileBetween(x *sql.Between) (evalFn, error) {
	if _, ok := x.X.(*sql.Row); ok {
		var e sql.Expr = &sql.Binary{Op: "AND", L: &sql.Binary{Op: ">=", L: x.X, R: x.Lo}, R: &sql.Binary{Op: "<=", L: x.X, R: x.Hi}}
		if x.Not {
			e = &sql.Unary{Op: "NOT", X: e}
		}
		return c.compile(e)
	}
	fns, err := c.compileList([]sql.Expr{x.X, x.Lo, x.Hi})
	if err != nil {
		return nil, err
	}
	xlo, clo := c.comparison(x.X, x.Lo)
	xhi, chi := c.comparison(x.X, x.Hi)
	lo, hi, not := clo.apply(x.Lo, fns[1]), chi.apply(x.Hi, fns[2]), x.Not
	return func(e *env) (any, error) {
		v, err := fns[0](e)
		if err != nil || v == nil {
			return nil, err
		}
		lv, err := lo(e)
		if err != nil {
			return nil, err
		}
		if lv != nil && value.Compare(xlo.of(v), lv) < 0 {
			return boolVal(not), nil
		}
		hv, err := hi(e)
		if err != nil {
			return nil, err
		}
		if hv != nil && value.Compare(xhi.of(v), hv) > 0 {
			return boolVal(not), nil
		}
		if lv == nil || hv == nil {
			return nil, nil
		}
		return boolVal(!not), nil
	}, nil
}

// compileIn compiles x [NOT] IN (list) and x [NOT] IN (SELECT ...). Only the
// left side's type and collation convert the values of a list.
func (c *compiler) compileIn(x *sql.In) (evalFn, error) {
	if x.Sub != nil {
		return c.compileInSubquery(x)
	}
	not := x.Not
	if row, ok := x.X.(*sql.Row); ok {
		alts := make([]evalFn, len(x.List))
		for i, item := range x.List {
			ls, rs, _, err := rowPair(row, item)
			if err != nil {
				return nil, err
			}
			if alts[i], err = c.compileRowComparison("=", ls, rs); err != nil {
				return nil, err
			}
		}
		return func(e *env) (any, error) {
			sawNull := false
			for _, f := range alts {
				v, err := f(e)
				if err != nil {
					return nil, err
				}
				if hit, known := value.Truthy(v); hit {
					return boolVal(!not), nil
				} else if !known {
					sawNull = true
				}
			}
			if sawNull {
				return nil, nil
			}
			return boolVal(not), nil
		}, nil
	}
	lhs, err := c.compile(x.X)
	if err != nil {
		return nil, err
	}
	list, err := c.compileList(x.List)
	if err != nil {
		return nil, err
	}
	fold := collationConv(c.collationOf(x.X))
	lhs = fold.apply(x.X, lhs)
	_, item := affinityConv(c.affinityOf(x.X), value.NoAffinity)
	item = item.then(fold)
	// A long list of literals is looked up in a set.
	if len(list) > 8 {
		set, hasNull := make(map[string]bool, len(list)), false
		for _, a := range x.List {
			lit, ok := a.(*sql.Literal)
			if !ok {
				set = nil
				break
			}
			if lit.Value == nil {
				hasNull = true
			} else {
				set[string(numKey(item.of(lit.Value)))] = true
			}
		}
		if set != nil {
			return func(e *env) (any, error) {
				v, err := lhs(e)
				if err != nil || v == nil {
					return nil, err
				}
				if set[string(numKey(v))] {
					return boolVal(!not), nil
				}
				if hasNull {
					return nil, nil
				}
				return boolVal(not), nil
			}, nil
		}
	}
	for i := range list {
		list[i] = item.apply(x.List[i], list[i])
	}
	return func(e *env) (any, error) {
		v, err := lhs(e)
		if err != nil {
			return nil, err
		}
		if v == nil {
			if len(list) == 0 { // nothing is in the empty list, not even NULL
				return boolVal(not), nil
			}
			return nil, nil
		}
		sawNull := false
		for _, f := range list {
			w, err := f(e)
			if err != nil {
				return nil, err
			}
			if w == nil {
				sawNull = true
			} else if value.Compare(v, w) == 0 {
				return boolVal(!not), nil
			}
		}
		if sawNull {
			return nil, nil
		}
		return boolVal(not), nil
	}, nil
}

// ---- LIKE, GLOB, REGEXP ----

func (c *compiler) compileLike(x *sql.Like) (evalFn, error) {
	parts := []sql.Expr{x.X, x.Pattern}
	if x.Escape != nil {
		parts = append(parts, x.Escape)
	}
	fns, err := c.compileList(parts)
	if err != nil {
		return nil, err
	}
	if lit, ok := x.Pattern.(*sql.Literal); ok && x.Op == "REGEXP" && lit.Value != nil {
		if _, err := compiledRegexp(value.ToString(lit.Value)); err != nil {
			return nil, err
		}
	}
	op, not := x.Op, x.Not
	return func(e *env) (any, error) {
		v, err := fns[0](e)
		if err != nil {
			return nil, err
		}
		p, err := fns[1](e)
		if err != nil {
			return nil, err
		}
		args := [3]any{p, v}
		n := 2
		if len(fns) > 2 {
			if args[2], err = fns[2](e); err != nil {
				return nil, err
			}
			n = 3
		}
		m, err := matchText(op, args[:n])
		if err != nil || m == nil {
			return nil, err
		}
		return boolVal((m == int64(1)) != not), nil
	}, nil
}

// matchText is the function form of the operators: like(pattern, text
// [, escape]), glob(pattern, text) and regexp(pattern, text).
func matchText(op string, a []any) (any, error) {
	for _, v := range a {
		if v == nil {
			return nil, nil
		}
	}
	p, s := value.ToString(a[0]), value.ToString(a[1])
	switch op {
	case "GLOB":
		return boolVal(globMatch(p, s)), nil
	case "REGEXP":
		re, err := compiledRegexp(p)
		if err != nil {
			return nil, err
		}
		return boolVal(re.MatchString(s)), nil
	}
	esc := rune(-1)
	if len(a) > 2 {
		text := value.ToString(a[2])
		r, n := utf8.DecodeRuneInString(text)
		if n == 0 || n != len(text) {
			return nil, errors.New("bangdb: ESCAPE expression must be a single character")
		}
		esc = r
	}
	return boolVal(likeMatch(p, s, esc)), nil
}

// likeMatch implements LIKE with % and _, ignoring case. The character after
// esc (-1: none) stands for itself.
func likeMatch(p, s string, esc rune) bool {
	pi, si := 0, 0
	star, mark := -1, 0 // pattern position after the last %, text position it is tried at
	for si < len(s) {
		if pi < len(p) {
			r, n := rune(p[pi]), 1
			if r >= utf8.RuneSelf {
				r, n = utf8.DecodeRuneInString(p[pi:])
			}
			plain := false
			if r == esc {
				if pi+n >= len(p) {
					return false // nothing follows the escape character
				}
				next, m := utf8.DecodeRuneInString(p[pi+n:])
				r, n, plain = next, n+m, true
			}
			if r == '%' && !plain {
				pi += n
				star, mark = pi, si
				continue
			}
			t, m := rune(s[si]), 1
			if t >= utf8.RuneSelf {
				t, m = utf8.DecodeRuneInString(s[si:])
			}
			if r == '_' && !plain || r == t || foldASCII(r) == foldASCII(t) {
				pi += n
				si += m
				continue
			}
		}
		if star < 0 {
			return false
		}
		_, m := utf8.DecodeRuneInString(s[mark:])
		mark += m
		pi, si = star, mark
	}
	for pi < len(p) && p[pi] == '%' && esc != '%' {
		pi++
	}
	return pi == len(p)
}

// globMatch implements GLOB: * any text, ? any character, [abc], [a-z] and
// [^a-z] a character of a set. It is case-sensitive.
func globMatch(p, s string) bool {
	pi, si := 0, 0
	star, mark := -1, 0
	for si < len(s) {
		if pi < len(p) {
			if p[pi] == '*' {
				pi++
				star, mark = pi, si
				continue
			}
			t, m := utf8.DecodeRuneInString(s[si:])
			if n := globOne(p[pi:], t); n > 0 {
				pi += n
				si += m
				continue
			}
		}
		if star < 0 {
			return false
		}
		_, m := utf8.DecodeRuneInString(s[mark:])
		mark += m
		pi, si = star, mark
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// globOne matches t with the first element of p and returns the element's
// length, or 0 if it does not match.
func globOne(p string, t rune) int {
	r, n := utf8.DecodeRuneInString(p)
	switch r {
	case '?':
		return n
	default:
		if r == t {
			return n
		}
		return 0
	case '[':
	}
	i := 1
	not := i < len(p) && p[i] == '^'
	if not {
		i++
	}
	hit, first := false, true
	for {
		if i >= len(p) {
			return 0 // no closing bracket: nothing matches
		}
		lo, m := utf8.DecodeRuneInString(p[i:])
		if lo == ']' && !first {
			i++
			break
		}
		first = false
		i += m
		hi := lo
		if i+1 < len(p) && p[i] == '-' && p[i+1] != ']' {
			hi, m = utf8.DecodeRuneInString(p[i+1:])
			i += 1 + m
		}
		hit = hit || lo <= t && t <= hi
	}
	if hit == not {
		return 0
	}
	return i
}

// regexps caches compiled patterns (Go's RE2 syntax, linear time).
var regexps struct {
	sync.RWMutex
	m map[string]*regexp.Regexp
}

func compiledRegexp(p string) (*regexp.Regexp, error) {
	regexps.RLock()
	re := regexps.m[p]
	regexps.RUnlock()
	if re != nil {
		return re, nil
	}
	re, err := regexp.Compile(p)
	if err != nil {
		return nil, fmt.Errorf("bangdb: invalid regular expression %q: %w", p, err)
	}
	regexps.Lock()
	if regexps.m == nil || len(regexps.m) >= 256 {
		regexps.m = map[string]*regexp.Regexp{}
	}
	regexps.m[p] = re
	regexps.Unlock()
	return re, nil
}
