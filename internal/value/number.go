package value

import (
	"encoding/hex"
	"math"
	"strconv"
	"strings"
)

// ParseNumber converts numeric text to an int64 or float64. Spaces around
// the number are allowed; words such as "nan" and "inf", hexadecimal and
// digit separators are not numbers.
func ParseNumber(s string) (any, bool) {
	s = strings.TrimSpace(s)
	n := numberPrefix(s)
	if n == 0 || n != len(s) {
		return nil, false
	}
	return parseDecimalText(s), true
}

// NumberPrefix converts the longest prefix of s that is a number, ignoring
// leading spaces; it is 0 if there is none.
func NumberPrefix(s string) any {
	s = strings.TrimLeft(s, " \t\r\n\v\f")
	if n := numberPrefix(s); n > 0 {
		return parseDecimalText(s[:n])
	}
	return int64(0)
}

// IntegerPrefix converts the longest prefix of s that is an integer, as
// CAST(text AS INTEGER) does. Values out of range are clamped.
func IntegerPrefix(s string) int64 {
	s = strings.TrimLeft(s, " \t\r\n\v\f")
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	n, _ := strconv.ParseInt(s[:i], 10, 64) // clamps on overflow, 0 if empty
	return n
}

func parseDecimalText(s string) any {
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i
	}
	f, _ := strconv.ParseFloat(s, 64) // out of range: ±Inf
	return f
}

// numberPrefix returns the length of the number s starts with:
// [+-] digits [. digits] [e [+-] digits], with at least one digit.
func numberPrefix(s string) int {
	i, digits := 0, 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	run := func() {
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
			digits++
		}
	}
	run()
	if i < len(s) && s[i] == '.' {
		i++
		run()
	}
	if digits == 0 {
		return 0
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		end := i
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		digits = 0
		if run(); digits == 0 {
			return end
		}
	}
	return i
}

// FloatToInt truncates f toward zero, clamped to the int64 range (NaN: 0).
func FloatToInt(f float64) int64 {
	switch {
	case math.IsNaN(f):
		return 0
	case f >= math.MaxInt64:
		return math.MaxInt64
	case f <= math.MinInt64:
		return math.MinInt64
	}
	return int64(f)
}

// ---- affinity ----

// Affinity is the class of an operand's type that decides how a comparison
// converts the other operand.
type Affinity int

const (
	NoAffinity Affinity = iota
	NumericAffinity
	TextAffinity
	BlobAffinity
)

// AffinityOf returns the affinity of a column of type t.
func AffinityOf(t Type) Affinity {
	switch t {
	case Integer, Real:
		return NumericAffinity
	case Text:
		return TextAffinity
	case Any, Blob:
		return BlobAffinity
	}
	if _, _, ok := DecimalSpec(t); ok {
		return NumericAffinity
	}
	return NoAffinity
}

// ToNumeric converts numeric text to a number; other values stay as they
// are. Text that a float64 cannot hold exactly becomes a Decimal if it fits.
func ToNumeric(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	n, ok := ParseNumber(s)
	if !ok {
		return v
	}
	if f, isF := n.(float64); isF {
		if d, err := ParseDecimal(strings.TrimSpace(s)); err == nil {
			if back, err := DecimalFromFloat(f); err != nil || back.Cmp(d) != 0 {
				return d
			}
		}
	}
	return n
}

// ToText converts a number to its text; other values stay as they are.
func ToText(v any) any {
	switch v.(type) {
	case int64, float64, Decimal:
		return ToString(v)
	}
	return v
}

// Quote formats v as an SQL literal that reads back as the same value.
func Quote(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		switch {
		case math.IsInf(x, 1):
			return "9e999"
		case math.IsInf(x, -1):
			return "-9e999"
		case math.IsNaN(x):
			return "NULL"
		}
		if x == 0 && math.Signbit(x) {
			return "-0.0"
		}
		return formatReal(x)
	case []byte:
		return "X'" + strings.ToUpper(hex.EncodeToString(x)) + "'"
	}
	// Decimals become text, which keeps every digit; the column's type
	// converts it back.
	return "'" + strings.ReplaceAll(Format(v), "'", "''") + "'"
}
