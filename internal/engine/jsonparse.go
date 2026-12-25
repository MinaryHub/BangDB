package engine

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// The parser of JSON text. Like SQLite it also reads JSON5: comments,
// trailing commas, member names without quotes, strings in single quotes and
// with more escapes, and numbers such as +1, .5, 0x1F, Infinity and NaN.

type jsonParser struct {
	s        string
	i        int  // position of the next byte
	extended bool // something was JSON5, not JSON
	bad      int  // position of the error
	depth    int
}

// parseJSON returns the value of a JSON or JSON5 text.
func parseJSON(s string) (any, error) {
	v, _, bad := scanJSON(s)
	if bad >= 0 {
		return nil, errMalformedJSON
	}
	return v, nil
}

// parseStrictJSON is parseJSON for JSON as of RFC 8259 only.
func parseStrictJSON(s string) (any, error) {
	v, extended, bad := scanJSON(s)
	if bad >= 0 || extended {
		return nil, errMalformedJSON
	}
	return v, nil
}

// scanJSON parses a text. extended reports whether it is JSON5 but not JSON;
// bad is the position of the first error, or -1.
func scanJSON(s string) (v any, extended bool, bad int) {
	p := jsonParser{s: s}
	p.space()
	if p.i == len(s) {
		return nil, false, 0 // as in SQLite: an empty text is wrong from the start
	}
	v, ok := p.value()
	if !ok {
		return nil, false, p.bad
	}
	if p.space(); p.i < len(s) {
		return nil, false, p.i
	}
	return v, p.extended, -1
}

func (p *jsonParser) fail(pos int) (any, bool) {
	p.bad = pos
	return nil, false
}

// next returns the next byte, 0 at the end.
func (p *jsonParser) next() byte { return p.at(p.i) }

func (p *jsonParser) at(i int) byte {
	if i < len(p.s) {
		return p.s[i]
	}
	return 0
}

// space skips white space and comments.
func (p *jsonParser) space() {
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			n := json5Space(p.s[p.i:])
			if n == 0 {
				return
			}
			p.i += n
			p.extended = true
		}
	}
}

// json5Space returns the length of the white space of JSON5 or the comment
// that s starts with, or 0.
func json5Space(s string) int {
	switch c := s[0]; {
	case c == '\v' || c == '\f':
		return 1
	case c == '/' && len(s) > 1 && s[1] == '*':
		if end := strings.Index(s[2:], "*/"); end >= 0 {
			return end + 4
		}
	case c == '/' && len(s) > 1 && s[1] == '/':
		if end := strings.IndexAny(s, "\n\r\u2028\u2029"); end >= 0 {
			return end
		}
		return len(s)
	case c >= utf8.RuneSelf:
		switch r, n := utf8.DecodeRuneInString(s); {
		case r == 0xa0, r == 0x1680, 0x2000 <= r && r <= 0x200a, r == 0x2028, r == 0x2029, r == 0x202f, r == 0x205f, r == 0x3000, r == 0xfeff:
			return n
		}
	}
	return 0
}

func (p *jsonParser) value() (any, bool) {
	switch c := p.next(); {
	case c == '"' || c == '\'':
		return p.str()
	case c == '[':
		return p.array()
	case c == '{':
		return p.object()
	case '0' <= c && c <= '9' || c == '-' || c == '+' || c == '.':
		return p.number()
	case c == 't' && p.word("true"):
		return true, true
	case c == 'f' && p.word("false"):
		return false, true
	case c == 'n' && p.word("null"):
		return nil, true
	case p.names("infinity", "inf"):
		return json.Number("9e999"), true
	case p.names("nan", "qnan", "snan"):
		return nil, true
	}
	return p.fail(p.i)
}

// word reads a literal that no letter or digit follows.
func (p *jsonParser) word(w string) bool {
	end := p.i + len(w)
	if !strings.HasPrefix(p.s[p.i:], w) || isAlnum(p.at(end)) {
		return false
	}
	p.i = end
	return true
}

// names reads one of the words, in any case, that stand for numbers in JSON5.
func (p *jsonParser) names(words ...string) bool {
	for _, w := range words {
		end := p.i + len(w)
		if end <= len(p.s) && strings.EqualFold(p.s[p.i:end], w) && !isAlnum(p.at(end)) {
			p.i, p.extended = end, true
			return true
		}
	}
	return false
}

func isDigit(c byte) bool { return '0' <= c && c <= '9' }

func isHexDigit(c byte) bool { return isDigit(c) || 'a' <= c|0x20 && c|0x20 <= 'f' }

func isAlnum(c byte) bool { return isDigit(c) || 'a' <= c|0x20 && c|0x20 <= 'z' }

func (p *jsonParser) array() (any, bool) {
	if p.depth++; p.depth > maxJSONDepth {
		return p.fail(p.i)
	}
	arr := []any{}
	for p.i++; ; {
		if p.space(); p.next() == ']' {
			p.extended = p.extended || len(arr) > 0 // after a comma
			break
		}
		v, ok := p.value()
		if !ok {
			return nil, false
		}
		arr = append(arr, v)
		if p.space(); p.next() == ']' {
			break
		} else if p.next() != ',' {
			return p.fail(p.i)
		}
		p.i++
	}
	p.i++
	p.depth--
	return arr, true
}

func (p *jsonParser) object() (any, bool) {
	if p.depth++; p.depth > maxJSONDepth {
		return p.fail(p.i)
	}
	obj := &jsonObj{}
	for p.i++; ; {
		if p.space(); p.next() == '}' {
			p.extended = p.extended || len(obj.keys) > 0 // after a comma
			break
		}
		k, ok := p.key()
		if !ok {
			return nil, false
		}
		if p.space(); p.next() != ':' {
			return p.fail(p.i)
		}
		p.i++
		p.space()
		v, ok := p.value()
		if !ok {
			return nil, false
		}
		// Repeated labels are kept, as in SQLite: lookups find the first.
		obj.keys, obj.vals = append(obj.keys, k.(string)), append(obj.vals, v)
		if p.space(); p.next() == '}' {
			break
		} else if p.next() != ',' {
			return p.fail(p.i)
		}
		p.i++
	}
	p.i++
	p.depth--
	return obj, true
}

// key reads the name of a member: a string or, in JSON5, an identifier.
func (p *jsonParser) key() (any, bool) {
	if c := p.next(); c == '"' || c == '\'' {
		return p.str()
	}
	start := p.i
	for p.i < len(p.s) {
		c := p.s[p.i]
		switch {
		case isAlnum(c) && (p.i > start || !isDigit(c)), c == '_', c == '$', c >= utf8.RuneSelf && json5Space(p.s[p.i:]) == 0:
			p.i++
			continue
		case c == '\\' && p.at(p.i+1) == 'u' && p.hex(p.i+2, 4):
			p.i += 6
			continue
		}
		break
	}
	if p.i == start {
		return p.fail(start)
	}
	p.extended = true
	k, ok := unescapeJSON(p.s[start:p.i])
	if !ok {
		return p.fail(start)
	}
	return k, true
}

// hex reports whether the n bytes at position i are hexadecimal digits.
func (p *jsonParser) hex(i, n int) bool {
	for k := i; k < i+n; k++ {
		if !isHexDigit(p.at(k)) {
			return false
		}
	}
	return true
}

func (p *jsonParser) number() (any, bool) {
	start, i := p.i, p.i
	extended := false
	if c := p.s[i]; c == '-' || c == '+' {
		extended = c == '+'
		i++
		if !isDigit(p.at(i)) && p.at(i) != '.' {
			p.i = i
			if !p.names("infinity", "inf") {
				return p.fail(start)
			}
			return json.Number(strings.TrimPrefix(p.s[start:i], "+") + "9e999"), true
		}
	}
	if p.at(i) == '0' && p.at(i+1)|0x20 == 'x' {
		if !isHexDigit(p.at(i + 2)) {
			return p.fail(start + 1)
		}
		for i += 2; isHexDigit(p.at(i)); i++ {
		}
		extended = true
	} else {
		if p.at(i) == '0' && isDigit(p.at(i+1)) {
			return p.fail(start + 1)
		}
		digits := func() int {
			from := i
			for isDigit(p.at(i)) {
				i++
			}
			return i - from
		}
		whole := digits()
		if p.at(i) == '.' {
			i++
			frac := digits()
			if whole+frac == 0 {
				return p.fail(start)
			}
			extended = extended || whole == 0 || frac == 0
		}
		if e := i; p.at(i)|0x20 == 'e' {
			if i++; p.at(i) == '+' || p.at(i) == '-' {
				i++
			}
			if digits() == 0 {
				return p.fail(e)
			}
		}
	}
	p.i = i
	if !extended {
		return json.Number(p.s[start:i]), true
	}
	p.extended = true
	n, ok := jsonNumber(p.s[start:i], true)
	if !ok {
		return p.fail(start)
	}
	return n, true
}

// str reads a string.
func (p *jsonParser) str() (any, bool) {
	quote := p.s[p.i]
	p.extended = p.extended || quote == '\''
	start := p.i + 1
	plain := true
	for i := start; i < len(p.s); i++ {
		switch c := p.s[i]; {
		case c == quote:
			p.i = i + 1
			text := p.s[start:i]
			if plain && utf8.ValidString(text) {
				return text, true
			}
			text, ok := unescapeJSON(text)
			if !ok {
				return p.fail(start)
			}
			return text, true
		case c == '\\':
			plain = false
			i++
			n, extended := p.escape(i)
			if n == 0 {
				return p.fail(i)
			}
			p.extended = p.extended || extended
			i += n - 1
		case c == 0:
			return p.fail(i)
		case c < ' ':
			p.extended = true
		}
	}
	return p.fail(len(p.s))
}

// escape returns the length of the escape whose backslash is before position
// i, or 0, and whether only JSON5 has it.
func (p *jsonParser) escape(i int) (int, bool) {
	switch c := p.at(i); c {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		return 1, false
	case 'u':
		if p.hex(i+1, 4) {
			return 5, false
		}
	case '\'', 'v', '\n':
		return 1, true
	case '0':
		if !isDigit(p.at(i + 1)) {
			return 1, true
		}
	case 'x':
		if p.hex(i+1, 2) {
			return 3, true
		}
	case '\r':
		if p.at(i+1) == '\n' {
			return 2, true
		}
		return 1, true
	default:
		if i < len(p.s) {
			if r, n := utf8.DecodeRuneInString(p.s[i:]); r == 0x2028 || r == 0x2029 {
				return n, true
			}
		}
	}
	return 0, false
}

// unescapeJSON replaces the escapes of JSON and JSON5 in the text of a
// string. What is not UTF-8 becomes U+FFFD.
func unescapeJSON(s string) (string, bool) {
	p := jsonParser{s: s}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if c := s[i]; c != '\\' {
			if c < utf8.RuneSelf {
				b.WriteByte(c)
				i++
				continue
			}
			r, n := utf8.DecodeRuneInString(s[i:])
			b.WriteRune(r)
			i += n
			continue
		}
		i++
		n, _ := p.escape(i)
		if n == 0 {
			return "", false
		}
		switch c := s[i]; c {
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'v':
			b.WriteByte('\v')
		case '0':
			b.WriteByte(0)
		case 'x', 'u':
			r := hexRune(s[i+1 : i+n])
			if utf16.IsSurrogate(r) {
				second := rune(-1)
				if p.at(i+n) == '\\' && p.at(i+n+1) == 'u' && p.hex(i+n+2, 4) {
					second = hexRune(s[i+n+2 : i+n+6])
				}
				if r = utf16.DecodeRune(r, second); r != utf8.RuneError {
					n += 6
				}
			}
			b.WriteRune(r)
		case '"', '\\', '/', '\'':
			b.WriteByte(c)
		} // else the end of a line: nothing
		i += n
	}
	return b.String(), true
}

func hexRune(s string) rune {
	n, _ := strconv.ParseUint(s, 16, 32)
	return rune(n)
}

// jsonNumber checks the text of a number; the numbers of JSON5 are turned
// into JSON.
func jsonNumber(s string, json5 bool) (json.Number, bool) {
	if json5 {
		sign := ""
		s = strings.TrimPrefix(s, "+")
		if rest, neg := strings.CutPrefix(s, "-"); neg {
			sign, s = "-", rest
		}
		if len(s) > 2 && (s[:2] == "0x" || s[:2] == "0X") {
			n, err := strconv.ParseUint(s[2:], 16, 64)
			if errors.Is(err, strconv.ErrRange) {
				return json.Number(sign + "9e999"), true
			} else if err != nil {
				return "", false
			}
			if n > math.MaxInt64 {
				return json.Number(sign + strconv.FormatFloat(float64(n), 'e', -1, 64)), true
			}
			return json.Number(sign + strconv.FormatUint(n, 10)), true
		}
		if strings.HasPrefix(s, ".") {
			s = "0" + s
		}
		if i := strings.IndexByte(s, '.'); i >= 0 && (i+1 == len(s) || !isDigit(s[i+1])) {
			s = s[:i+1] + "0" + s[i+1:]
		}
		s = sign + s
	}
	if s == "" || s[0] != '-' && !isDigit(s[0]) || !isDigit(s[len(s)-1]) { // no space around it
		return "", false
	}
	return json.Number(s), json.Valid([]byte(s))
}
