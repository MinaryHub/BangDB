package engine

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// JSONB: the binary form of JSON that the jsonb functions return, in the
// format of SQLite. Every function that takes JSON also takes JSONB.
//
// An element is a header and a payload. The low half of the first byte is
// the type; the high half is the size of the payload (0 to 11) or says that
// the size follows in 1, 2, 4 or 8 bytes (12 to 15), big endian. Scalars
// have their JSON text as payload, arrays and objects their elements (for
// objects label, value, label, ...).
const (
	jbNull = iota
	jbTrue
	jbFalse
	jbInt
	jbInt5   // JSON5 number that is not JSON, such as 0x1F
	jbFloat  //
	jbFloat5 // such as .5 or 5.
	jbText   // needs no escapes in JSON or SQL
	jbTextJ  // with JSON escapes
	jbText5  // with JSON5 escapes
	jbTextRaw
	jbArray
	jbObject
)

const maxJSONDepth = 1000

// jsonbHead appends the header of an element with a payload of n bytes.
func jsonbHead(b []byte, typ, n int) []byte {
	switch {
	case n <= 11:
		return append(b, byte(n<<4|typ))
	case n <= math.MaxUint8:
		return append(b, byte(12<<4|typ), byte(n))
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(b, byte(13<<4|typ)), uint16(n))
	}
	return binary.BigEndian.AppendUint32(append(b, byte(14<<4|typ)), uint32(n))
}

// encodeJSONB appends the JSON value v (see parseJSON) as JSONB.
func encodeJSONB(b []byte, v any) []byte {
	leaf := func(typ int, s string) []byte { return append(jsonbHead(b, typ, len(s)), s...) }
	container := func(typ int, content []byte) []byte { return append(jsonbHead(b, typ, len(content)), content...) }
	switch x := v.(type) {
	case nil:
		return append(b, jbNull)
	case bool:
		if x {
			return append(b, jbTrue)
		}
		return append(b, jbFalse)
	case json.Number:
		if strings.ContainsAny(string(x), ".eE") {
			return leaf(jbFloat, string(x))
		}
		return leaf(jbInt, string(x))
	case string:
		var sb strings.Builder
		writeJSONString(&sb, x)
		s := sb.String()
		if s = s[1 : len(s)-1]; strings.IndexByte(s, '\\') >= 0 {
			return leaf(jbTextJ, s)
		}
		return leaf(jbText, s)
	case []any:
		var content []byte
		for _, e := range x {
			content = encodeJSONB(content, e)
		}
		return container(jbArray, content)
	}
	var content []byte
	o := v.(*jsonObj)
	for i, k := range o.keys {
		content = encodeJSONB(encodeJSONB(content, k), o.vals[i])
	}
	return container(jbObject, content)
}

// decodeJSONB returns the JSON value of b; ok is false if b is not JSONB.
func decodeJSONB(b []byte) (v any, ok bool) {
	v, rest, ok := jsonbValue(b, 0)
	return v, ok && len(rest) == 0
}

func jsonbValue(b []byte, depth int) (v any, rest []byte, ok bool) {
	if len(b) == 0 || depth > maxJSONDepth {
		return nil, nil, false
	}
	typ, n, head := int(b[0]&15), uint64(b[0]>>4), 1
	if n > 11 {
		head += 1 << (n - 12)
		if len(b) < head {
			return nil, nil, false
		}
		size := uint64(0)
		for _, c := range b[1:head] {
			size = size<<8 | uint64(c)
		}
		n = size
	}
	if n > uint64(len(b)-head) {
		return nil, nil, false
	}
	data, rest := b[head:head+int(n)], b[head+int(n):]
	switch typ {
	case jbNull, jbTrue, jbFalse:
		if n > 0 {
			return nil, nil, false
		}
		if typ != jbNull {
			v = typ == jbTrue
		}
		return v, rest, true
	case jbInt, jbFloat, jbInt5, jbFloat5:
		v, ok = jsonNumber(string(data), typ == jbInt5 || typ == jbFloat5)
		return v, rest, ok
	case jbText, jbTextRaw:
		return string(data), rest, utf8.Valid(data)
	case jbTextJ:
		v, err := parseJSON(`"` + string(data) + `"`)
		_, ok := v.(string)
		return v, rest, err == nil && ok
	case jbText5:
		v, ok := unescapeJSON5(string(data))
		return v, rest, ok
	case jbArray:
		arr := []any{}
		for len(data) > 0 {
			if v, data, ok = jsonbValue(data, depth+1); !ok {
				return nil, nil, false
			}
			arr = append(arr, v)
		}
		return arr, rest, true
	case jbObject:
		o := &jsonObj{}
		for len(data) > 0 {
			var key any
			if key, data, ok = jsonbValue(data, depth+1); !ok {
				return nil, nil, false
			}
			k, isText := key.(string)
			if v, data, ok = jsonbValue(data, depth+1); !ok || !isText {
				return nil, nil, false
			}
			o.keys, o.vals = append(o.keys, k), append(o.vals, v)
		}
		return o, rest, true
	}
	return nil, nil, false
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
			if err != nil {
				return "", false
			}
			return json.Number(sign + strconv.FormatUint(n, 10)), true
		}
		if strings.HasPrefix(s, ".") {
			s = "0" + s
		}
		if i := strings.IndexByte(s, '.'); i >= 0 && (i+1 == len(s) || s[i+1] < '0' || s[i+1] > '9') {
			s = s[:i+1] + "0" + s[i+1:]
		}
		s = sign + s
	}
	digit := func(c byte) bool { return '0' <= c && c <= '9' }
	if s == "" || s[0] != '-' && !digit(s[0]) || !digit(s[len(s)-1]) { // no space around it
		return "", false
	}
	return json.Number(s), json.Valid([]byte(s))
}

// unescapeJSON5 replaces the escapes of a JSON5 string.
func unescapeJSON5(s string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i++; i == len(s) {
			return "", false
		}
		switch s[i] {
		case '\'':
			b.WriteByte('\'')
		case 'v':
			b.WriteByte('\v')
		case '0':
			b.WriteByte(0)
		case '\n':
		case 'x':
			if i+2 >= len(s) {
				return "", false
			}
			n, err := strconv.ParseUint(s[i+1:i+3], 16, 8)
			if err != nil {
				return "", false
			}
			b.WriteRune(rune(n))
			i += 2
		case 'u':
			end := i + 5
			if end+6 <= len(s) && s[end] == '\\' && s[end+1] == 'u' {
				end += 6 // perhaps the second half of a surrogate pair
			}
			v, err := parseJSON(`"` + s[i-1:min(end, len(s))] + `"`)
			t, ok := v.(string)
			if err != nil || !ok {
				return "", false
			}
			b.WriteString(t)
			i = end - 1
		default:
			v, err := parseJSON(`"\` + s[i:i+1] + `"`)
			t, ok := v.(string)
			if err != nil || !ok {
				return "", false
			}
			b.WriteString(t)
		}
	}
	return b.String(), utf8.ValidString(b.String())
}

// asJSONB makes the jsonb variant of a function that returns JSON text.
func asJSONB(fn func([]any) (any, error)) func([]any) (any, error) {
	return func(a []any) (any, error) {
		v, err := fn(a)
		s, ok := v.(string)
		if err != nil || !ok {
			return v, err
		}
		doc, err := parseJSON(s)
		if err != nil {
			return nil, err
		}
		return encodeJSONB(nil, doc), nil
	}
}

// fnJSONBExtract is jsonb_extract: json_extract with arrays and objects as
// JSONB.
func fnJSONBExtract(a []any) (any, error) {
	if len(a) != 2 {
		return asJSONB(fnJSONExtract)(a)
	}
	v, ok, err := jsonAt(a)
	if !ok {
		return nil, err
	}
	return jsonbResult(v), nil
}

// jsonbResult is fromJSON with arrays and objects as JSONB.
func jsonbResult(v any) any {
	switch v.(type) {
	case []any, *jsonObj:
		return encodeJSONB(nil, v)
	}
	return fromJSON(v)
}

// jsonbAcc makes the jsonb variant of a JSON aggregate.
type jsonbAcc struct{ accumulator }

func (a jsonbAcc) result() (any, error) {
	return asJSONB(func([]any) (any, error) { return a.accumulator.result() })(nil)
}

func init() {
	for name, f := range map[string]scalarFunc{
		"JSONB":              {1, 1, asJSONB(fnJSON), nil},
		"JSONB_EXTRACT":      {2, -1, fnJSONBExtract, nil},
		"JSONB_ARRAY":        {0, -1, asJSONB(fnJSONArray), nil},
		"JSONB_OBJECT":       {0, -1, asJSONB(fnJSONObject), nil},
		"JSONB_SET":          {1, -1, asJSONB(func(a []any) (any, error) { return fnJSONEdit(a, jsonSetMode) }), nil},
		"JSONB_INSERT":       {1, -1, asJSONB(func(a []any) (any, error) { return fnJSONEdit(a, jsonInsertMode) }), nil},
		"JSONB_REPLACE":      {1, -1, asJSONB(func(a []any) (any, error) { return fnJSONEdit(a, jsonReplaceMode) }), nil},
		"JSONB_ARRAY_INSERT": {1, -1, asJSONB(func(a []any) (any, error) { return fnJSONEdit(a, jsonArrayMode) }), nil},
		"JSONB_REMOVE":       {1, -1, asJSONB(fnJSONRemove), nil},
		"JSONB_PATCH":        {2, 2, asJSONB(fnJSONPatch), nil},
	} {
		scalarFuncs[name] = f
	}
}
