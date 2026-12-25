// Package value defines SQL values, their comparison rules and their binary
// encodings (row records and order-preserving index keys).
//
// A value is one of the Go types: nil (NULL), int64, float64, string, []byte,
// or Decimal (exact decimals of DECIMAL(p,s) columns).
package value

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
)

// Type is a declared column type.
type Type string

const (
	Any Type = "ANY"

	// Unknown is the type of an expression that is not a column.
	Unknown Type = "?"
	Integer Type = "INTEGER"
	Real    Type = "REAL"
	Text    Type = "TEXT"
	Blob    Type = "BLOB"
)

// ParseType maps a declared SQL type name to a storage type, using
// SQLite-like name rules (e.g. VARCHAR(20) -> TEXT, BIGINT -> INTEGER).
func ParseType(name string) Type {
	n := strings.ToUpper(name)
	if t, ok := parseDecimalDecl(n); ok {
		return t
	}
	switch {
	case n == "":
		return Any
	case strings.Contains(n, "INT"), strings.HasPrefix(n, "BOOL"):
		return Integer
	case strings.Contains(n, "CHAR"), strings.Contains(n, "CLOB"), strings.Contains(n, "TEXT"),
		strings.Contains(n, "DATE"), strings.Contains(n, "TIME"), strings.Contains(n, "UUID"), strings.Contains(n, "JSON"):
		return Text
	case strings.Contains(n, "BLOB"), strings.Contains(n, "BINARY"), strings.Contains(n, "BYTE"):
		return Blob
	case strings.Contains(n, "REAL"), strings.Contains(n, "FLOA"), strings.Contains(n, "DOUB"),
		strings.Contains(n, "NUM"), strings.Contains(n, "DEC"):
		return Real
	}
	return Any
}

// Normalize converts common Go types to canonical value types.
func Normalize(v any) (any, error) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) {
			return nil, nil // not a number: NULL, as in SQLite
		}
		return x, nil
	case nil, int64, string, []byte, Decimal:
		return x, nil
	case int:
		return int64(x), nil
	case int8:
		return int64(x), nil
	case int16:
		return int64(x), nil
	case int32:
		return int64(x), nil
	case uint8:
		return int64(x), nil
	case uint16:
		return int64(x), nil
	case uint32:
		return int64(x), nil
	case uint:
		if uint64(x) > math.MaxInt64 {
			return nil, fmt.Errorf("bangdb: integer %d out of range", x)
		}
		return int64(x), nil
	case uint64:
		if x > math.MaxInt64 {
			return nil, fmt.Errorf("bangdb: integer %d out of range", x)
		}
		return int64(x), nil
	case float32:
		return Normalize(float64(x))
	case bool:
		if x {
			return int64(1), nil
		}
		return int64(0), nil
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano), nil
	}
	return nil, fmt.Errorf("bangdb: unsupported argument type %T", v)
}

// ErrTypeMismatch is returned when a value cannot be stored in a column.
var ErrTypeMismatch = errors.New("type mismatch")

// Coerce converts v to the column type t, or fails if that would lose
// information.
func Coerce(v any, t Type) (any, error) {
	if v == nil || t == Any {
		return v, nil
	}
	if p, sc, ok := DecimalSpec(t); ok {
		return coerceDecimal(v, p, sc)
	}
	switch t {
	case Integer:
		switch x := v.(type) {
		case int64:
			return x, nil
		case Decimal:
			if d, err := x.Rescale(0); err == nil && d.Cmp(x) == 0 {
				return d.Unscaled, nil
			}
		case float64:
			if x == math.Trunc(x) && x >= math.MinInt64 && x < math.MaxInt64 {
				return int64(x), nil
			}
		case string:
			if n, ok := ParseNumber(x); ok {
				return Coerce(n, Integer)
			}
		}
	case Real:
		switch x := v.(type) {
		case Decimal:
			return x.Float64(), nil
		case int64:
			return float64(x), nil
		case float64:
			return x, nil
		case string:
			switch n, _ := ParseNumber(x); n := n.(type) {
			case int64:
				return float64(n), nil
			case float64:
				return n, nil
			}
		}
	case Text:
		switch x := v.(type) {
		case string:
			return x, nil
		case int64, float64, Decimal:
			return ToString(x), nil
		}
	case Blob:
		switch x := v.(type) {
		case []byte:
			return x, nil
		case string:
			return []byte(x), nil
		}
	}
	return nil, fmt.Errorf("%w: cannot store %s value %s in %s column", ErrTypeMismatch, TypeOf(v), Format(v), t)
}

// TypeOf returns the storage type name of a value.
func TypeOf(v any) string {
	switch v.(type) {
	case nil:
		return "NULL"
	case int64:
		return "INTEGER"
	case float64:
		return "REAL"
	case string:
		return "TEXT"
	case []byte:
		return "BLOB"
	case Decimal:
		return "DECIMAL"
	}
	return fmt.Sprintf("%T", v)
}

// Format renders a value for display.
func Format(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		// Plain decimal notation for ordinary magnitudes, exponent otherwise.
		if a := math.Abs(x); a == 0 || a >= 1e-6 && a < 1e15 {
			return strconv.FormatFloat(x, 'f', -1, 64)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	case string:
		return x
	case []byte:
		return fmt.Sprintf("x'%x'", x)
	case Decimal:
		return x.String()
	}
	return fmt.Sprint(v)
}

// ToString converts v (not NULL) to text as SQL does: unlike Format, which is
// for people, it writes a REAL so that it can be told from an INTEGER (2.0),
// and takes the bytes of a BLOB as they are.
func ToString(v any) string {
	switch x := v.(type) {
	case float64:
		return formatReal(x)
	case []byte:
		return string(x)
	}
	return Format(v)
}

func formatReal(x float64) string {
	if math.IsInf(x, 0) {
		if x > 0 {
			return "Inf"
		}
		return "-Inf"
	}
	if x == 0 {
		return "0.0" // also for -0.0
	}
	verb := byte('f')
	if a := math.Abs(x); a < 1e-4 || a >= 1e17 {
		verb = 'e'
	}
	s := strconv.FormatFloat(x, verb, -1, 64)
	if !strings.Contains(s, ".") {
		if i := strings.IndexByte(s, 'e'); i >= 0 {
			return s[:i] + ".0" + s[i:]
		}
		s += ".0"
	}
	return s
}

func rank(v any) int {
	switch v.(type) {
	case nil:
		return 0
	case int64, float64, Decimal:
		return 1
	case string:
		return 2
	default:
		return 3
	}
}

// Compare defines a total order: NULL < numbers < text < blob. Integers and
// reals compare numerically.
func Compare(a, b any) int {
	ra, rb := rank(a), rank(b)
	if ra != rb {
		return cmpInt(ra, rb)
	}
	if da, ok := a.(Decimal); ok {
		return cmpDecimal(da, b)
	}
	if db, ok := b.(Decimal); ok {
		return -cmpDecimal(db, a)
	}
	switch x := a.(type) {
	case nil:
		return 0
	case int64:
		if y, ok := b.(int64); ok {
			return cmpInt64(x, y)
		}
		return cmpIntFloat(x, b.(float64))
	case float64:
		if y, ok := b.(int64); ok {
			return -cmpIntFloat(y, x)
		}
		return cmpFloat(x, b.(float64))
	case string:
		return strings.Compare(x, b.(string))
	case []byte:
		return bytes.Compare(x, b.([]byte))
	}
	return 0
}

// cmpDecimal compares a decimal with another number, exactly.
func cmpDecimal(d Decimal, b any) int {
	switch y := b.(type) {
	case Decimal:
		return d.Cmp(y)
	case int64:
		return d.Cmp(DecimalFromInt(y))
	case float64:
		if math.IsNaN(y) {
			return 1
		}
		if math.IsInf(y, 0) {
			return -int(math.Copysign(1, y))
		}
		// Through the float's shortest decimal form, so that a literal
		// 0.1 (a float) equals DECIMAL 0.10.
		if f, ok := exactDecimal(y); ok {
			return d.Cmp(f)
		}
		return d.rat().Cmp(new(big.Rat).SetFloat64(y))
	}
	return 0
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func cmpInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// cmpIntFloat compares exactly, also where a float64 cannot hold i.
func cmpIntFloat(i int64, f float64) int {
	const exact = 1 << 53
	switch {
	case -exact <= i && i <= exact || math.IsNaN(f):
		return cmpFloat(float64(i), f)
	case f >= math.MaxInt64: // 2^63 as a float
		return -1
	case f < math.MinInt64:
		return 1
	}
	t := math.Trunc(f)
	if c := cmpInt64(i, int64(t)); c != 0 {
		return c
	}
	return cmpFloat(t, f)
}

// Truthy evaluates a value as a SQL boolean: NULL is unknown (nil, false).
func Truthy(v any) (bool, bool) {
	switch x := v.(type) {
	case nil:
		return false, false
	case int64:
		return x != 0, true
	case float64:
		return x != 0, true
	case Decimal:
		return x.Unscaled != 0, true
	case string:
		switch n, _ := ParseNumber(x); n := n.(type) {
		case int64:
			return n != 0, true
		case float64:
			return n != 0, true
		}
		return false, true
	case []byte:
		return len(x) > 0, true
	}
	return false, true
}

// ---- Row encoding ----

const (
	tagNull  = 0
	tagInt   = 1
	tagFloat = 2
	tagText  = 3
	tagBlob  = 4
	tagDec   = 5 // varint unscaled, scale byte
)

// EncodeRow serializes a row of values.
func EncodeRow(vals []any) []byte {
	b := binary.AppendUvarint(nil, uint64(len(vals)))
	for _, v := range vals {
		switch x := v.(type) {
		case nil:
			b = append(b, tagNull)
		case int64:
			b = append(b, tagInt)
			b = binary.AppendVarint(b, x)
		case float64:
			b = append(b, tagFloat)
			b = binary.BigEndian.AppendUint64(b, math.Float64bits(x))
		case string:
			b = append(b, tagText)
			b = binary.AppendUvarint(b, uint64(len(x)))
			b = append(b, x...)
		case []byte:
			b = append(b, tagBlob)
			b = binary.AppendUvarint(b, uint64(len(x)))
			b = append(b, x...)
		case Decimal:
			b = append(b, tagDec)
			b = binary.AppendVarint(b, x.Unscaled)
			b = append(b, x.Scale)
		default:
			panic(fmt.Sprintf("value: cannot encode %T", v))
		}
	}
	return b
}

var errBadRow = errors.New("bangdb: corrupt row record")

// DecodeRow parses a row produced by EncodeRow.
func DecodeRow(b []byte) ([]any, error) {
	n, k := binary.Uvarint(b)
	if k <= 0 {
		return nil, errBadRow
	}
	b = b[k:]
	if n > uint64(len(b)) { // every value takes at least one byte
		return nil, errBadRow
	}
	vals := make([]any, 0, n)
	for i := uint64(0); i < n; i++ {
		if len(b) == 0 {
			return nil, errBadRow
		}
		tag := b[0]
		b = b[1:]
		switch tag {
		case tagNull:
			vals = append(vals, nil)
		case tagInt:
			x, k := binary.Varint(b)
			if k <= 0 {
				return nil, errBadRow
			}
			vals = append(vals, x)
			b = b[k:]
		case tagDec:
			x, k := binary.Varint(b)
			if k <= 0 || len(b) <= k || b[k] > MaxDecimalScale {
				return nil, errBadRow
			}
			vals = append(vals, Decimal{x, b[k]})
			b = b[k+1:]
		case tagFloat:
			if len(b) < 8 {
				return nil, errBadRow
			}
			vals = append(vals, math.Float64frombits(binary.BigEndian.Uint64(b)))
			b = b[8:]
		case tagText, tagBlob:
			l, k := binary.Uvarint(b)
			if k <= 0 || uint64(len(b)-k) < l {
				return nil, errBadRow
			}
			data := b[k : k+int(l)]
			if tag == tagText {
				vals = append(vals, string(data))
			} else {
				vals = append(vals, append([]byte(nil), data...))
			}
			b = b[k+int(l):]
		default:
			return nil, errBadRow
		}
	}
	return vals, nil
}

// DecodeCols stores the values of a row produced by EncodeRow in dst, but
// only those of the columns marked in want, which may be shorter than dst.
// It returns the number of values in the row.
func DecodeCols(dst []any, b []byte, want []bool) (int, error) {
	n, k := binary.Uvarint(b)
	if k <= 0 {
		return 0, errBadRow
	}
	b = b[k:]
	if n > uint64(len(b)) {
		return 0, errBadRow
	}
	for i := 0; i < len(want) && i < int(n); i++ {
		if len(b) == 0 {
			return 0, errBadRow
		}
		tag := b[0]
		b = b[1:]
		switch tag {
		case tagNull:
			if want[i] {
				dst[i] = nil
			}
		case tagInt:
			x, k := binary.Varint(b)
			if k <= 0 {
				return 0, errBadRow
			}
			if want[i] {
				dst[i] = x
			}
			b = b[k:]
		case tagDec:
			x, k := binary.Varint(b)
			if k <= 0 || len(b) <= k || b[k] > MaxDecimalScale {
				return 0, errBadRow
			}
			if want[i] {
				dst[i] = Decimal{x, b[k]}
			}
			b = b[k+1:]
		case tagFloat:
			if len(b) < 8 {
				return 0, errBadRow
			}
			if want[i] {
				dst[i] = math.Float64frombits(binary.BigEndian.Uint64(b))
			}
			b = b[8:]
		case tagText, tagBlob:
			l, k := binary.Uvarint(b)
			if k <= 0 || uint64(len(b)-k) < l {
				return 0, errBadRow
			}
			if want[i] {
				if data := b[k : k+int(l)]; tag == tagText {
					dst[i] = string(data)
				} else {
					dst[i] = append([]byte(nil), data...)
				}
			}
			b = b[k+int(l):]
		default:
			return 0, errBadRow
		}
	}
	return int(n), nil
}

// ---- Order-preserving key encoding ----

// Key tags are ordered so that byte-wise comparison matches Compare for
// values of the same column type.
const (
	keyNull  = 0x05
	keyInt   = 0x10
	keyFloat = 0x11
	keyDec   = 0x12 // 16-byte value at scale 18 (order), then the scale
	keyText  = 0x20
	keyBlob  = 0x30
)

// MinNonNullKey is a prefix that sorts after every NULL key.
var MinNonNullKey = []byte{keyNull + 1}

// AppendKey appends an order-preserving, prefix-free encoding of v.
func AppendKey(b []byte, v any) []byte {
	switch x := v.(type) {
	case nil:
		return append(b, keyNull)
	case int64:
		b = append(b, keyInt)
		return binary.BigEndian.AppendUint64(b, uint64(x)^(1<<63))
	case float64:
		bits := math.Float64bits(x)
		if x == 0 {
			bits = 0 // treat -0 as +0
		}
		if bits&(1<<63) != 0 {
			bits = ^bits
		} else {
			bits |= 1 << 63
		}
		b = append(b, keyFloat)
		return binary.BigEndian.AppendUint64(b, bits)
	case string:
		b = append(b, keyText)
		return appendEscaped(b, []byte(x))
	case []byte:
		b = append(b, keyBlob)
		return appendEscaped(b, x)
	case Decimal:
		// value * 10^(18-scale) fits 128 bits; offset by 2^127 so that
		// bytes order as numbers, whatever the scale.
		n := new(big.Int).Mul(big.NewInt(x.Unscaled), big.NewInt(pow10[MaxDecimalScale-int(x.Scale)]))
		n.Add(n, new(big.Int).Lsh(big.NewInt(1), 127))
		var buf [16]byte
		n.FillBytes(buf[:])
		b = append(b, keyDec)
		b = append(b, buf[:]...)
		return append(b, x.Scale)
	}
	panic(fmt.Sprintf("value: cannot key-encode %T", v))
}

// AppendEqualKey appends a key under which values that compare equal
// collide, unlike AppendKey, which keeps 1, 1.0 and DECIMAL 1.00 apart.
func AppendEqualKey(b []byte, v any) []byte {
	switch x := v.(type) {
	case float64:
		if x == math.Trunc(x) {
			if x >= math.MinInt64 && x < math.MaxInt64 {
				v = int64(x)
			}
		} else if d, ok := exactDecimal(x); ok {
			v = d.trimmed()
		}
	case Decimal:
		if d := x.trimmed(); d.Scale == 0 {
			v = d.Unscaled
		} else {
			v = d
		}
	}
	return AppendKey(b, v)
}

// appendEscaped writes 0x00 as 0x00 0xFF and terminates with 0x00 0x01, so
// that the encoding is prefix-free and keeps lexicographic order.
func appendEscaped(b, data []byte) []byte {
	for _, c := range data {
		if c == 0 {
			b = append(b, 0, 0xFF)
		} else {
			b = append(b, c)
		}
	}
	return append(b, 0, 1)
}

// EncodeRowID encodes a rowid as an order-preserving 8-byte key.
func EncodeRowID(id int64) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(id)^(1<<63))
}

// DecodeRowID is the inverse of EncodeRowID.
func DecodeRowID(b []byte) int64 {
	return int64(binary.BigEndian.Uint64(b) ^ (1 << 63))
}

// DecodeKey decodes n values encoded by AppendKey from the start of b. ok
// is false if b does not hold n complete values.
func DecodeKey(b []byte, n int) (vals []any, ok bool) {
	vals = make([]any, 0, n)
	for len(vals) < n {
		if len(b) == 0 {
			return nil, false
		}
		tag := b[0]
		b = b[1:]
		switch tag {
		case keyNull:
			vals = append(vals, nil)
		case keyInt:
			if len(b) < 8 {
				return nil, false
			}
			vals = append(vals, int64(binary.BigEndian.Uint64(b)^(1<<63)))
			b = b[8:]
		case keyDec:
			if len(b) < 17 || b[16] > MaxDecimalScale {
				return nil, false
			}
			n := new(big.Int).SetBytes(b[:16])
			n.Sub(n, new(big.Int).Lsh(big.NewInt(1), 127))
			n.Quo(n, big.NewInt(pow10[MaxDecimalScale-int(b[16])]))
			vals = append(vals, Decimal{n.Int64(), b[16]})
			b = b[17:]
		case keyFloat:
			if len(b) < 8 {
				return nil, false
			}
			bits := binary.BigEndian.Uint64(b)
			if bits&(1<<63) != 0 {
				bits &^= 1 << 63
			} else {
				bits = ^bits
			}
			vals = append(vals, math.Float64frombits(bits))
			b = b[8:]
		case keyText, keyBlob:
			var data []byte
			end := false
			for i := 0; i+1 < len(b); i++ {
				if b[i] != 0 {
					data = append(data, b[i])
					continue
				}
				if b[i+1] == 1 {
					b, end = b[i+2:], true
					break
				}
				data = append(data, 0) // 00 FF
				i++
			}
			if !end {
				return nil, false
			}
			if tag == keyText {
				vals = append(vals, string(data))
			} else {
				if data == nil {
					data = []byte{}
				}
				vals = append(vals, data)
			}
		default:
			return nil, false
		}
	}
	return vals, true
}
