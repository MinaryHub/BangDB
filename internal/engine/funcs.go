package engine

import (
	"crypto/md5"
	crand "crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/value"
)

// Scalar functions beyond the basic ones in expr.go. They follow SQLite
// where it has them, otherwise PostgreSQL.

// maxText limits the strings and BLOBs that functions such as repeat() and
// zeroblob() build from a number.
const maxText = 1 << 28

var errTooBig = errors.New("bangdb: string or blob too big")

func init() {
	for name, f := range map[string]scalarFunc{
		"PRINTF":       {0, -1, fnPrintf, nil},
		"FORMAT":       {0, -1, fnPrintf, nil},
		"QUOTE":        {1, 1, func(a []any) (any, error) { return value.Quote(a[0]), nil }, nil},
		"CHAR":         {0, -1, fnChar, nil},
		"UNICODE":      {1, 1, fnUnicode, nil},
		"UNHEX":        {1, 2, fnUnhex, nil},
		"OCTET_LENGTH": {1, 1, fnOctetLength, nil},
		"UNISTR":       {1, 1, fnUnistr, nil},
		"UNISTR_QUOTE": {1, 1, fnUnistrQuote, nil},
		"ZEROBLOB":     {1, 1, fnZeroblob, nil},
		"IIF":          {2, -1, nil, iif},
		"IF":           {2, -1, nil, iif},
		"LIKELY":       {1, 1, func(a []any) (any, error) { return a[0], nil }, nil},
		"UNLIKELY":     {1, 1, func(a []any) (any, error) { return a[0], nil }, nil},
		"LIKELIHOOD":   {2, 2, func(a []any) (any, error) { return a[0], nil }, nil},
		"RANDOM":       {0, 0, func([]any) (any, error) { return int64(rand.Uint64()), nil }, nil},
		"RANDOMBLOB":   {1, 1, fnRandomblob, nil},

		"LIKE":           {2, 3, func(a []any) (any, error) { return matchText("LIKE", a) }, nil},
		"GLOB":           {2, 2, func(a []any) (any, error) { return matchText("GLOB", a) }, nil},
		"REGEXP":         {2, 2, func(a []any) (any, error) { return matchText("REGEXP", a) }, nil},
		"REGEXP_LIKE":    {2, 2, func(a []any) (any, error) { return matchText("REGEXP", []any{a[1], a[0]}) }, nil},
		"REGEXP_REPLACE": {3, 3, fnRegexpReplace, nil},
		"REGEXP_SUBSTR":  {2, 2, fnRegexpSubstr, nil},

		"CONCAT":      {1, -1, fnConcat, nil},
		"CONCAT_WS":   {2, -1, fnConcatWS, nil},
		"LEFT":        {2, 2, fnLeft, nil},
		"RIGHT":       {2, 2, fnRight, nil},
		"LPAD":        {2, 3, func(a []any) (any, error) { return pad(a, true) }, nil},
		"RPAD":        {2, 3, func(a []any) (any, error) { return pad(a, false) }, nil},
		"REPEAT":      {2, 2, fnRepeat, nil},
		"REVERSE":     {1, 1, strFunc(reverse), nil},
		"STARTS_WITH": {2, 2, fnStartsWith, nil},
		"SPLIT_PART":  {3, 3, fnSplitPart, nil},
		"GREATEST":    {1, -1, func(a []any) (any, error) { return extreme(a, 1), nil }, nil},
		"LEAST":       {1, -1, func(a []any) (any, error) { return extreme(a, -1), nil }, nil},

		"MD5":    {1, 1, hashFunc(func(b []byte) []byte { h := md5.Sum(b); return h[:] }), nil},
		"SHA1":   {1, 1, hashFunc(func(b []byte) []byte { h := sha1.Sum(b); return h[:] }), nil},
		"SHA256": {1, 1, hashFunc(func(b []byte) []byte { h := sha256.Sum256(b); return h[:] }), nil},

		"GEN_RANDOM_UUID": {0, 0, fnUUID, nil},
		"UUID":            {0, 0, fnUUID, nil},

		"SIGN":           {1, 1, fnSign, nil},
		"CEIL":           {1, 1, roundFunc(math.Ceil), nil},
		"CEILING":        {1, 1, roundFunc(math.Ceil), nil},
		"FLOOR":          {1, 1, roundFunc(math.Floor), nil},
		"TRUNC":          {1, 1, roundFunc(math.Trunc), nil},
		"VERSION":        {0, 0, func([]any) (any, error) { return "BangDB " + Version(), nil }, nil},
		"SQLITE_VERSION": {0, 0, func([]any) (any, error) { return sqliteVersion, nil }, nil},
		// BangDB has none of SQLite's compile-time options.
		"SQLITE_COMPILEOPTION_USED": {1, 1, func(a []any) (any, error) {
			if a[0] == nil {
				return nil, nil
			}
			return int64(0), nil
		}, nil},
		"SQLITE_COMPILEOPTION_GET": {1, 1, func([]any) (any, error) { return nil, nil }, nil},

		"PI":  {0, 0, func([]any) (any, error) { return math.Pi, nil }, nil},
		"LOG": {1, 2, fnLog, nil},
	} {
		scalarFuncs[name] = f
	}
	for name, f := range map[string]func(float64) float64{
		"SQRT": math.Sqrt, "EXP": math.Exp, "LN": positive(math.Log), "LOG10": positive(math.Log10), "LOG2": positive(math.Log2),
		"SIN": math.Sin, "COS": math.Cos, "TAN": math.Tan, "ASIN": math.Asin, "ACOS": math.Acos, "ATAN": math.Atan,
		"SINH": math.Sinh, "COSH": math.Cosh, "TANH": math.Tanh, "ASINH": math.Asinh, "ACOSH": math.Acosh, "ATANH": math.Atanh,
		"DEGREES": func(x float64) float64 { return x * (180 / math.Pi) },
		"RADIANS": func(x float64) float64 { return x * (math.Pi / 180) },
	} {
		f := f
		scalarFuncs[name] = scalarFunc{1, 1, func(a []any) (any, error) {
			x, ok := mathArg(a[0])
			if !ok {
				return nil, nil
			}
			return realResult(f(x)), nil
		}, nil}
	}
	for name, f := range map[string]func(x, y float64) float64{
		"POW": math.Pow, "POWER": math.Pow, "ATAN2": math.Atan2, "MOD": math.Mod,
	} {
		f := f
		scalarFuncs[name] = scalarFunc{2, 2, func(a []any) (any, error) {
			x, ok := mathArg(a[0])
			y, ok2 := mathArg(a[1])
			if !ok || !ok2 {
				return nil, nil
			}
			return realResult(f(x, y)), nil
		}, nil}
	}
	for name, f := range map[string]func(c *compiler, f *sql.Func) (evalFn, error){
		"NULLIF":            compileNullif,
		"MIN":               func(c *compiler, f *sql.Func) (evalFn, error) { return compileExtreme(c, f, -1) },
		"MAX":               func(c *compiler, f *sql.Func) (evalFn, error) { return compileExtreme(c, f, 1) },
		"LAST_INSERT_ROWID": sessionFunc(func(s *session) int64 { return s.lastID.Load() }),
		"CHANGES":           sessionFunc(func(s *session) int64 { return s.changes.Load() }),
		"TOTAL_CHANGES":     sessionFunc(func(s *session) int64 { return s.total.Load() }),
		"CURRENT_TIMESTAMP": clockFunc("2006-01-02 15:04:05"),
		"CURRENT_DATE":      clockFunc("2006-01-02"),
		"CURRENT_TIME":      clockFunc("15:04:05"),
		"NOW":               clockFunc("2006-01-02T15:04:05.999999999Z07:00"),
	} {
		contextFuncs[name] = f
	}
}

// Version returns the version of the program (set by package bangdb).
var Version = func() string { return "dev" }

// sqliteVersion is the version of SQLite whose SQL BangDB follows. Libraries
// written for SQLite ask for it to find out what they may use (RETURNING,
// window functions, ...).
const sqliteVersion = "3.46.0"

// contextFuncs are the functions that need more than the values of their
// arguments: collations, the session or the time of the statement.
var contextFuncs = map[string]func(c *compiler, f *sql.Func) (evalFn, error){}

func argCount(f *sql.Func, lo, hi int) error {
	if len(f.Args) < lo || hi >= 0 && len(f.Args) > hi {
		return fmt.Errorf("bangdb: wrong number of arguments to %s()", f.Name)
	}
	return nil
}

func compileNullif(c *compiler, f *sql.Func) (evalFn, error) {
	if err := argCount(f, 2, 2); err != nil {
		return nil, err
	}
	args, err := c.compileList(f.Args)
	if err != nil {
		return nil, err
	}
	fold := collationConv(c.comparisonCollation(f.Args[0], f.Args[1]))
	return func(e *env) (any, error) {
		a, err := args[0](e)
		if err != nil {
			return nil, err
		}
		b, err := args[1](e)
		if err != nil || a == nil || b != nil && value.Compare(fold.of(a), fold.of(b)) == 0 {
			return nil, err
		}
		return a, nil
	}, nil
}

// compileExtreme compiles min(a, b, ...) and max(a, b, ...); the first
// argument with a collation decides how text compares.
func compileExtreme(c *compiler, f *sql.Func, sign int) (evalFn, error) {
	args, err := c.compileList(f.Args)
	if err != nil {
		return nil, err
	}
	coll := ""
	for _, a := range f.Args {
		if coll = c.collationOf(a); coll != "" {
			break
		}
	}
	fold := collationConv(coll)
	return func(e *env) (any, error) {
		var best any
		for i, a := range args {
			v, err := a(e)
			if err != nil || v == nil {
				return nil, err
			}
			if i == 0 || value.Compare(fold.of(v), fold.of(best))*sign > 0 {
				best = v
			}
		}
		return best, nil
	}, nil
}

// extreme returns the greatest (sign 1) or least value, ignoring NULLs.
func extreme(a []any, sign int) any {
	var best any
	for _, v := range a {
		if v != nil && (best == nil || value.Compare(v, best)*sign > 0) {
			best = v
		}
	}
	return best
}

func sessionFunc(get func(*session) int64) func(*compiler, *sql.Func) (evalFn, error) {
	return func(_ *compiler, f *sql.Func) (evalFn, error) {
		if err := argCount(f, 0, 0); err != nil {
			return nil, err
		}
		return func(e *env) (any, error) {
			if e.x == nil || e.x.session == nil {
				return int64(0), nil
			}
			return get(e.x.session), nil
		}, nil
	}
}

func clockFunc(layout string) func(*compiler, *sql.Func) (evalFn, error) {
	return func(_ *compiler, f *sql.Func) (evalFn, error) {
		if err := argCount(f, 0, 0); err != nil {
			return nil, err
		}
		return func(e *env) (any, error) { return e.now().Format(layout), nil }, nil
	}
}

// ---- conditions ----

// iif is iif(c1, v1 [, c2, v2 ...] [, otherwise]).
func iif(args []evalFn) evalFn {
	return func(e *env) (any, error) {
		i := 0
		for ; i+1 < len(args); i += 2 {
			c, err := args[i](e)
			if err != nil {
				return nil, err
			}
			if ok, _ := value.Truthy(c); ok {
				return args[i+1](e)
			}
		}
		if i < len(args) {
			return args[i](e)
		}
		return nil, nil
	}
}

// ---- numbers ----

// mathArg converts the argument of a mathematical function; what is not a
// number has no result, as in SQLite.
func mathArg(v any) (float64, bool) {
	if s, ok := v.(string); ok {
		n, ok := value.ParseNumber(s)
		if !ok {
			return 0, false
		}
		return toFloat(n), true
	}
	switch v.(type) {
	case int64, float64, value.Decimal:
		return toFloat(v), true
	}
	return 0, false
}

func positive(f func(float64) float64) func(float64) float64 {
	return func(x float64) float64 {
		if x <= 0 {
			return math.NaN()
		}
		return f(x)
	}
}

// roundFunc rounds to a whole number of the argument's own type.
func roundFunc(f func(float64) float64) func([]any) (any, error) {
	return func(a []any) (any, error) {
		switch x := a[0].(type) {
		case int64:
			return x, nil
		case value.Decimal:
			p := pow10i(x.Scale)
			q := x.Unscaled / p
			if r := x.Unscaled % p; r != 0 { // -1, 0 or 1 from the truncated value
				q += int64(f(math.Copysign(0.5, float64(r))))
			}
			return value.DecimalFromInt(q), nil
		}
		x, ok := mathArg(a[0])
		if !ok {
			return nil, nil
		}
		return f(x), nil
	}
}

func fnSign(a []any) (any, error) {
	x, ok := mathArg(a[0])
	switch {
	case !ok:
		return nil, nil
	case x > 0:
		return int64(1), nil
	case x < 0:
		return int64(-1), nil
	}
	return int64(0), nil
}

// fnLog is log(x), the base-10 logarithm, or log(base, x).
func fnLog(a []any) (any, error) {
	x, ok := mathArg(a[0])
	if !ok || x <= 0 {
		return nil, nil
	}
	if len(a) == 1 {
		return math.Log10(x), nil
	}
	y, ok := mathArg(a[1])
	if !ok || y <= 0 || x == 1 {
		return nil, nil
	}
	switch x {
	case 2:
		return math.Log2(y), nil
	case 10:
		return math.Log10(y), nil
	}
	return math.Log(y) / math.Log(x), nil
}

// roundReal rounds x to digits decimal places, halves away from zero.
// Negative digits round to tens, hundreds, ...
func roundReal(x float64, digits int64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	if digits < 0 {
		if digits < -308 {
			return 0
		}
		p := math.Pow(10, float64(-digits))
		return math.Round(x/p) * p
	}
	if math.Abs(x) >= 1<<52 {
		return x // no fraction
	}
	if digits == 0 {
		return math.Round(x)
	}
	digits = min(digits, 30)
	if digits <= 22 {
		p := math.Pow(10, float64(digits))
		y := x * p
		// Exactly halfway: away from zero.
		if t := math.Trunc(y); math.Abs(y-t) == 0.5 && math.FMA(x, p, -y) == 0 {
			return (t + math.Copysign(1, y)) / p
		}
	}
	r, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', int(digits), 64), 64)
	return r
}

// ---- text and BLOBs ----

// intArg converts an argument that is a count or position.
func intArg(v any) (int64, error) {
	if v == nil {
		return 0, nil
	}
	return toInteger(v)
}

func fnChar(a []any) (any, error) {
	var sb strings.Builder
	for _, v := range a {
		n, err := intArg(v)
		if err != nil {
			return nil, err
		}
		if n < 0 || n > unicode.MaxRune {
			n = unicode.ReplacementChar
		}
		sb.WriteRune(rune(n))
	}
	return sb.String(), nil
}

// fnUnistr replaces the escapes \XXXX, \uXXXX, \+XXXXXX, \UXXXXXXXX (code
// points in hexadecimal) and \\.
func fnUnistr(a []any) (any, error) {
	if a[0] == nil {
		return nil, nil
	}
	s := value.ToString(a[0])
	var b strings.Builder
	for {
		i := strings.IndexByte(s, '\\')
		if i < 0 {
			b.WriteString(s)
			return b.String(), nil
		}
		b.WriteString(s[:i])
		s = s[i+1:]
		skip, digits := 0, 4
		switch {
		case strings.HasPrefix(s, "\\"):
			b.WriteByte('\\')
			s = s[1:]
			continue
		case strings.HasPrefix(s, "u"):
			skip = 1
		case strings.HasPrefix(s, "+"):
			skip, digits = 1, 6
		case strings.HasPrefix(s, "U"):
			skip, digits = 1, 8
		}
		if len(s) < skip+digits {
			return nil, errUnistr
		}
		n, err := strconv.ParseUint(s[skip:skip+digits], 16, 32)
		if err != nil {
			return nil, errUnistr
		}
		b.WriteRune(rune(min(n, unicode.MaxRune+1))) // U+FFFD if it is no code point
		s = s[skip+digits:]
	}
}

var errUnistr = errors.New("bangdb: invalid Unicode escape")

// fnUnistrQuote is quote() for text with control characters: they are
// escaped in a call of unistr().
func fnUnistrQuote(a []any) (any, error) {
	s, ok := a[0].(string)
	if !ok || strings.IndexFunc(s, func(r rune) bool { return r < ' ' }) < 0 {
		return value.Quote(a[0]), nil
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c < ' ':
			fmt.Fprintf(&b, "\\u%04x", c)
		case c == '\\':
			b.WriteString("\\\\")
		default:
			b.WriteByte(c)
		}
	}
	return "unistr(" + value.Quote(b.String()) + ")", nil
}

func fnUnicode(a []any) (any, error) {
	if a[0] == nil {
		return nil, nil
	}
	s := value.ToString(a[0])
	if s == "" {
		return nil, nil
	}
	r, _ := utf8.DecodeRuneInString(s)
	return int64(r), nil
}

func fnOctetLength(a []any) (any, error) {
	switch x := a[0].(type) {
	case nil:
		return nil, nil
	case []byte:
		return int64(len(x)), nil
	}
	return int64(len(value.ToString(a[0]))), nil
}

// fnUnhex is unhex(text [, ignored characters]); NULL if the text is not
// hexadecimal.
func fnUnhex(a []any) (any, error) {
	if a[0] == nil || len(a) > 1 && a[1] == nil {
		return nil, nil
	}
	s := value.ToString(a[0])
	if len(a) > 1 {
		skip := value.ToString(a[1])
		// Ignored characters may separate bytes, not split them.
		var sb strings.Builder
		for _, r := range s {
			isHex := r < utf8.RuneSelf && strings.IndexByte("0123456789abcdefABCDEF", byte(r)) >= 0
			if !isHex && strings.ContainsRune(skip, r) {
				if sb.Len()%2 != 0 {
					return nil, nil
				}
				continue
			}
			sb.WriteRune(r)
		}
		s = sb.String()
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, nil
	}
	return b, nil
}

func fnZeroblob(a []any) (any, error) {
	n, err := intArg(a[0])
	if err != nil {
		return nil, err
	}
	if n > maxText {
		return nil, errTooBig
	}
	return make([]byte, max(n, 0)), nil
}

func fnRandomblob(a []any) (any, error) {
	n, err := intArg(a[0])
	if err != nil {
		return nil, err
	}
	if n > maxText {
		return nil, errTooBig
	}
	b := make([]byte, max(n, 1))
	_, err = crand.Read(b)
	return b, err
}

func fnUUID([]any) (any, error) {
	var b [16]byte
	if _, err := crand.Read(b[:]); err != nil {
		return nil, err
	}
	b[6], b[8] = b[6]&0x0F|0x40, b[8]&0x3F|0x80 // version 4, RFC 4122
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

func hashFunc(sum func([]byte) []byte) func([]any) (any, error) {
	return func(a []any) (any, error) {
		switch x := a[0].(type) {
		case nil:
			return nil, nil
		case []byte:
			return hex.EncodeToString(sum(x)), nil
		}
		return hex.EncodeToString(sum([]byte(value.ToString(a[0])))), nil
	}
}

func anyNull(a []any) bool {
	for _, v := range a {
		if v == nil {
			return true
		}
	}
	return false
}

func fnConcat(a []any) (any, error) {
	var sb strings.Builder
	for _, v := range a {
		if v != nil {
			sb.WriteString(value.ToString(v))
		}
	}
	return sb.String(), nil
}

func fnConcatWS(a []any) (any, error) {
	if a[0] == nil {
		return nil, nil
	}
	var parts []string
	for _, v := range a[1:] {
		if v != nil {
			parts = append(parts, value.ToString(v))
		}
	}
	return strings.Join(parts, value.ToString(a[0])), nil
}

// cutRunes returns the number of characters n of a string of length size
// stands for: a negative n leaves out that many.
func cutRunes(n int64, size int) int {
	if n < 0 {
		n += int64(size)
	}
	return int(max(0, min(n, int64(size))))
}

func fnLeft(a []any) (any, error) {
	if anyNull(a) {
		return nil, nil
	}
	n, err := toInteger(a[1])
	if err != nil {
		return nil, err
	}
	r := []rune(value.ToString(a[0]))
	return string(r[:cutRunes(n, len(r))]), nil
}

func fnRight(a []any) (any, error) {
	if anyNull(a) {
		return nil, nil
	}
	n, err := toInteger(a[1])
	if err != nil {
		return nil, err
	}
	r := []rune(value.ToString(a[0]))
	return string(r[len(r)-cutRunes(n, len(r)):]), nil
}

// pad is lpad / rpad(text, length [, fill]): longer text is cut.
func pad(a []any, left bool) (any, error) {
	if anyNull(a) {
		return nil, nil
	}
	n, err := toInteger(a[1])
	if err != nil {
		return nil, err
	}
	if n > maxText {
		return nil, errTooBig
	}
	r, fill := []rune(value.ToString(a[0])), []rune(" ")
	if len(a) > 2 {
		fill = []rune(value.ToString(a[2]))
	}
	size := int(max(n, 0))
	if size <= len(r) {
		return string(r[:size]), nil
	}
	if len(fill) == 0 {
		return string(r), nil
	}
	p := make([]rune, size-len(r))
	for i := range p {
		p[i] = fill[i%len(fill)]
	}
	if left {
		return string(p) + string(r), nil
	}
	return string(r) + string(p), nil
}

func fnRepeat(a []any) (any, error) {
	if anyNull(a) {
		return nil, nil
	}
	n, err := toInteger(a[1])
	if err != nil {
		return nil, err
	}
	s := value.ToString(a[0])
	if n <= 0 || s == "" {
		return "", nil
	}
	if n > maxText/int64(len(s)) {
		return nil, errTooBig
	}
	return strings.Repeat(s, int(n)), nil
}

func reverse(s string) string {
	r := []rune(s)
	for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
		r[i], r[j] = r[j], r[i]
	}
	return string(r)
}

func fnStartsWith(a []any) (any, error) {
	if anyNull(a) {
		return nil, nil
	}
	return boolVal(strings.HasPrefix(value.ToString(a[0]), value.ToString(a[1]))), nil
}

// fnSplitPart is split_part(text, separator, n): the n-th field, counted
// from the end if n is negative.
func fnSplitPart(a []any) (any, error) {
	if anyNull(a) {
		return nil, nil
	}
	n, err := toInteger(a[2])
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, errors.New("bangdb: split_part: the field position must not be zero")
	}
	parts := []string{value.ToString(a[0])}
	if sep := value.ToString(a[1]); sep != "" {
		parts = strings.Split(parts[0], sep)
	}
	if n < 0 {
		n += int64(len(parts)) + 1
	}
	if n < 1 || n > int64(len(parts)) {
		return "", nil
	}
	return parts[n-1], nil
}

// fnRegexpReplace is regexp_replace(text, pattern, replacement): every match
// is replaced; $1 or \1 is the first group.
func fnRegexpReplace(a []any) (any, error) {
	if anyNull(a) {
		return nil, nil
	}
	re, err := compiledRegexp(value.ToString(a[1]))
	if err != nil {
		return nil, err
	}
	with := value.ToString(a[2])
	for i := 0; i+1 < len(with); i++ {
		if with[i] == '\\' && with[i+1] >= '0' && with[i+1] <= '9' {
			with = with[:i] + "${" + with[i+1:i+2] + "}" + with[i+2:]
		}
	}
	return re.ReplaceAllString(value.ToString(a[0]), with), nil
}

// fnRegexpSubstr is regexp_substr(text, pattern): the first match, or NULL.
func fnRegexpSubstr(a []any) (any, error) {
	if anyNull(a) {
		return nil, nil
	}
	re, err := compiledRegexp(value.ToString(a[1]))
	if err != nil {
		return nil, err
	}
	s := value.ToString(a[0])
	at := re.FindStringIndex(s)
	if at == nil {
		return nil, nil
	}
	return s[at[0]:at[1]], nil
}

// ---- printf ----

// fnPrintf is printf(format, ...) with SQLite's conversions: %d %i %u %f %e
// %E %g %G %x %X %o %c %s %q %Q %w %p %n %%, the flags - + space 0 # , and !,
// and widths and precisions that may be '*'.
func fnPrintf(a []any) (any, error) {
	if len(a) == 0 || a[0] == nil {
		return nil, nil
	}
	format := value.ToString(a[0])
	args := a[1:]
	next := func() any {
		if len(args) == 0 {
			return nil
		}
		v := args[0]
		args = args[1:]
		return v
	}
	var sb strings.Builder
	for i := 0; i < len(format); {
		c := format[i]
		if c != '%' {
			sb.WriteByte(c)
			i++
			continue
		}
		start := i
		i++
		var f printfSpec
		f.prec = -1
	flags:
		for ; i < len(format); i++ {
			switch format[i] {
			case '-':
				f.left = true
			case '+':
				f.sign = "+"
			case ' ':
				if f.sign == "" {
					f.sign = " "
				}
			case '0':
				f.zero = true
			case '#':
				f.alt = true
			case ',':
				f.comma = true
			case '!':
				f.alt2 = true
			default:
				break flags
			}
		}
		number := func() (int, error) {
			if i < len(format) && format[i] == '*' {
				i++
				n, err := printfInt(next())
				return int(max(-maxText, min(n, maxText))), err
			}
			n := 0
			for ; i < len(format) && format[i] >= '0' && format[i] <= '9'; i++ {
				n = min(n*10+int(format[i]-'0'), maxText)
			}
			return n, nil
		}
		var err error
		if f.width, err = number(); err != nil {
			return nil, err
		}
		if f.width < 0 {
			f.left, f.width = true, -f.width
		}
		if i < len(format) && format[i] == '.' {
			i++
			if f.prec, err = number(); err != nil {
				return nil, err
			}
			if f.prec < 0 {
				f.prec = -f.prec
			}
		}
		for i < len(format) && (format[i] == 'l' || format[i] == 'h') {
			i++
		}
		if i == len(format) {
			if start == len(format)-1 {
				sb.WriteByte('%') // a lone % at the end
			}
			break
		}
		conv := format[i]
		i++
		if conv == '%' {
			sb.WriteByte('%')
			continue
		}
		out, ok, err := f.format(conv, next)
		if err != nil {
			return nil, err
		}
		if !ok {
			break // an unknown conversion ends the text
		}
		if sb.Len()+len(out) > maxText {
			return nil, errTooBig
		}
		sb.WriteString(out)
	}
	return sb.String(), nil
}

type printfSpec struct {
	left, zero, alt, alt2, comma bool
	sign                         string
	width, prec                  int
}

// printfInt converts like CAST(v AS INTEGER).
func printfInt(v any) (int64, error) {
	if v == nil {
		return 0, nil
	}
	n, err := fnCast([]any{v, "INTEGER"})
	i, _ := n.(int64)
	return i, err
}

func (f *printfSpec) format(conv byte, next func() any) (string, bool, error) {
	switch conv {
	case 'd', 'i', 'u', 'x', 'X', 'o', 'p':
		n, err := printfInt(next())
		if err != nil {
			return "", false, err
		}
		sign, digits := "", ""
		switch conv {
		case 'd', 'i':
			sign = f.sign
			if n < 0 {
				sign = "-"
			}
			digits = strconv.FormatUint(uint64(max(n, -n)), 10)
			if n == math.MinInt64 {
				digits = strconv.FormatUint(1<<63, 10)
			}
		case 'u':
			digits = strconv.FormatUint(uint64(n), 10)
		case 'o':
			digits = strconv.FormatUint(uint64(n), 8)
			if f.alt && n != 0 {
				sign = "0"
			}
		default:
			digits = strconv.FormatUint(uint64(n), 16)
			if f.alt && n != 0 {
				sign = "0x"
			}
			if conv != 'x' {
				digits, sign = strings.ToUpper(digits), strings.ToUpper(sign)
			}
		}
		if f.prec > len(digits) {
			digits = strings.Repeat("0", f.prec-len(digits)) + digits
		}
		return f.pad(sign, digits, f.comma && (conv == 'd' || conv == 'i' || conv == 'u')), true, nil
	case 'f', 'e', 'E', 'g', 'G':
		v := next()
		if s, ok := v.(string); ok {
			v = value.NumberPrefix(s)
		} else if b, ok := v.([]byte); ok {
			v = value.NumberPrefix(string(b))
		}
		return f.real(conv, v), true, nil
	case 'c':
		s := ""
		if v := next(); v != nil {
			s = value.ToString(v)
		}
		r, n := utf8.DecodeRuneInString(s)
		s = s[:n]
		if n == 0 {
			s = string(rune(0))
		} else if f.prec > 1 {
			s = strings.Repeat(string(r), f.prec)
		}
		return f.pad("", s, false), true, nil
	case 's', 'z', 'q', 'Q', 'w':
		v := next()
		s := ""
		if v != nil {
			s = value.ToString(v)
		} else if conv == 'q' || conv == 'w' {
			s = "(NULL)"
		}
		if f.prec >= 0 {
			if r := []rune(s); len(r) > f.prec {
				s = string(r[:f.prec])
			}
		}
		switch conv {
		case 'q':
			s = strings.ReplaceAll(s, "'", "''")
		case 'w':
			s = strings.ReplaceAll(s, `"`, `""`)
		case 'Q':
			if s = "'" + strings.ReplaceAll(s, "'", "''") + "'"; v == nil {
				s = "NULL"
			}
		}
		f.zero = false
		return f.pad("", s, false), true, nil
	case 'n':
		return "", true, nil
	}
	return "", false, nil
}

// pad joins sign and digits, adding thousands separators and the field's
// width.
func (f *printfSpec) pad(sign, digits string, comma bool) string {
	n := f.width - utf8.RuneCountInString(sign) - utf8.RuneCountInString(digits)
	if f.zero && !f.left && n > 0 {
		digits, n = strings.Repeat("0", n)+digits, 0
	}
	if comma {
		whole, rest := digits, ""
		if i := strings.IndexAny(digits, ".e"); i >= 0 {
			whole, rest = digits[:i], digits[i:]
		}
		var sb strings.Builder
		for i, c := range whole {
			if i > 0 && (len(whole)-i)%3 == 0 {
				sb.WriteByte(',')
			}
			sb.WriteRune(c)
		}
		digits = sb.String() + rest
		n = f.width - len(sign) - utf8.RuneCountInString(digits)
	}
	s := sign + digits
	if n <= 0 {
		return s
	}
	if f.left {
		return s + strings.Repeat(" ", n)
	}
	return strings.Repeat(" ", n) + s
}

// real formats a floating-point conversion. Digits come from the exact value
// of x, with halves rounded away from zero.
func (f *printfSpec) real(conv byte, v any) string {
	x := 0.0
	if v != nil {
		x = toFloat(v)
	}
	sign := f.sign
	if x < 0 || x == 0 && math.Signbit(x) {
		if x != 0 {
			sign = "-"
		}
		x = -x
	}
	if math.IsInf(x, 0) || math.IsNaN(x) {
		f.zero = false
		return f.pad(sign, "Inf", false)
	}
	prec := f.prec
	if prec < 0 {
		prec = 6
	}
	// SQLite shows 16 significant digits, or 26 with the ! flag.
	limit := 16
	if f.alt2 {
		limit = 26
	}
	upper := conv == 'E' || conv == 'G'
	trim := false
	exp := 0
	if x != 0 {
		exp = decimalExponent(x)
	}
	if conv == 'g' || conv == 'G' {
		prec = max(prec, 1)
		_, exp = roundDigits(x, prec, exp)
		trim = !f.alt
		if exp < -4 || exp > prec-1 {
			conv = 'e'
			prec--
		} else {
			conv = 'f'
			prec -= exp + 1
		}
	}
	var digits string
	if conv == 'f' {
		d, e := roundDigits(x, min(exp+1+prec, limit), exp)
		digits = fixedDigits(d, e, prec)
	} else {
		d, e := roundDigits(x, min(prec+1, limit), exp)
		for len(d) < prec+1 {
			d += "0"
		}
		digits = d[:1]
		if prec > 0 {
			digits += "." + d[1:prec+1]
		}
		exp = e
	}
	if trim && strings.Contains(digits, ".") {
		digits = strings.TrimRight(strings.TrimRight(digits, "0"), ".")
	} else if f.alt && !strings.Contains(digits, ".") {
		digits += "."
	}
	if f.alt2 && !strings.Contains(digits, ".") {
		digits += ".0"
	} else if f.alt2 {
		if digits = strings.TrimRight(digits, "0"); strings.HasSuffix(digits, ".") {
			digits += "0"
		}
	}
	if conv != 'f' {
		digits += fmt.Sprintf("e%+03d", exp)
		if upper {
			digits = strings.ToUpper(digits)
		}
	}
	return f.pad(sign, digits, f.comma)
}

// decimalExponent returns e with 10^e <= x < 10^(e+1), for x > 0.
func decimalExponent(x float64) int {
	s := strconv.FormatFloat(x, 'e', -1, 64)
	e, _ := strconv.Atoi(s[strings.IndexByte(s, 'e')+1:])
	return e
}

// roundDigits returns the first n significant digits of x >= 0, whose
// decimal exponent is exp, and the exponent after rounding. n <= 0 leaves at
// most the carry of the rounding.
func roundDigits(x float64, n, exp int) (string, int) {
	if x == 0 || n < 0 {
		return "0", 0
	}
	// round(x * 10^(n-1-exp)), exactly
	r := new(big.Rat).SetFloat64(x)
	p := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(max(n-1-exp, exp+1-n))), nil)
	if n-1-exp >= 0 {
		r.Mul(r, new(big.Rat).SetInt(p))
	} else {
		r.Quo(r, new(big.Rat).SetInt(p))
	}
	num := new(big.Int).Lsh(r.Num(), 1)
	num.Add(num, r.Denom())
	q := num.Quo(num, new(big.Int).Lsh(r.Denom(), 1))
	d := q.String()
	if len(d) > n { // a carry: 9.99 -> 10.0
		exp++
	}
	if q.Sign() == 0 {
		return "0", 0
	}
	return d, exp
}

// fixedDigits writes the digits d with exponent exp and prec decimals.
func fixedDigits(d string, exp, prec int) string {
	whole, frac := "0", ""
	if exp >= 0 {
		for len(d) < exp+1 {
			d += "0"
		}
		whole, frac = d[:exp+1], d[exp+1:]
	} else {
		frac = strings.Repeat("0", -exp-1) + d
	}
	if len(frac) > prec {
		frac = frac[:prec]
	}
	if prec == 0 {
		return whole
	}
	return whole + "." + frac + strings.Repeat("0", prec-len(frac))
}
