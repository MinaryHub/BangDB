package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/knoxxr/bangdb/internal/sql"
	"github.com/knoxxr/bangdb/internal/value"
)

// JSON functions. JSON documents are TEXT values; they are parsed for each
// call into a small value model (nil, bool, json.Number, string, []any,
// *jsonObj) that keeps the order of object members.
//
// A TEXT argument of a JSON constructor (json_array, json_object, json_set,
// ...) is stored as a JSON string, unless it comes straight from another
// JSON function or the -> operator: such arguments are marked jsonText at
// compile time and embedded as JSON.

type jsonText string

type jsonObj struct {
	keys []string
	vals []any
}

func (o *jsonObj) index(k string) int {
	for i, key := range o.keys {
		if key == k {
			return i
		}
	}
	return -1
}

var errMalformedJSON = errors.New("bangdb: malformed JSON")

func parseJSON(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	v, err := decodeJSON(dec)
	if err != nil {
		return nil, errMalformedJSON
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errMalformedJSON
	}
	return v, nil
}

func decodeJSON(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '[':
			arr := []any{}
			for dec.More() {
				v, err := decodeJSON(dec)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			_, err := dec.Token()
			return arr, err
		case '{':
			obj := &jsonObj{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				k, _ := kt.(string)
				v, err := decodeJSON(dec)
				if err != nil {
					return nil, err
				}
				// Repeated labels are kept, as in SQLite: lookups find the first.
				obj.keys, obj.vals = append(obj.keys, k), append(obj.vals, v)
			}
			_, err := dec.Token()
			return obj, err
		}
		return nil, errMalformedJSON
	default:
		return t, nil // nil, bool, json.Number, string
	}
}

func writeJSON(b *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case json.Number:
		b.WriteString(string(x))
	case string:
		writeJSONString(b, x)
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJSON(b, e)
		}
		b.WriteByte(']')
	case *jsonObj:
		b.WriteByte('{')
		for i, k := range x.keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJSONString(b, k)
			b.WriteByte(':')
			writeJSON(b, x.vals[i])
		}
		b.WriteByte('}')
	}
}

func writeJSONString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for i := 0; i < len(s); {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' && c < utf8.RuneSelf {
			b.WriteByte(c)
			i++
			continue
		}
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 {
				fmt.Fprintf(b, `\u%04x`, c)
			} else {
				r, n := utf8.DecodeRuneInString(s[i:])
				b.WriteRune(r) // invalid UTF-8 becomes U+FFFD
				i += n
				continue
			}
		}
		i++
	}
	b.WriteByte('"')
}

func jsonString(v any) string {
	var b strings.Builder
	writeJSON(&b, v)
	return b.String()
}

// toJSON converts an SQL value to a JSON value.
func toJSON(v any) (any, error) {
	switch x := v.(type) {
	case nil, string:
		return x, nil
	case jsonText:
		return parseJSON(string(x))
	case int64:
		return json.Number(strconv.FormatInt(x, 10)), nil
	case value.Decimal:
		return json.Number(x.String()), nil
	case float64:
		switch {
		case math.IsNaN(x):
			return nil, nil
		case math.IsInf(x, 1):
			return json.Number("9e999"), nil
		case math.IsInf(x, -1):
			return json.Number("-9e999"), nil
		}
		s := strconv.FormatFloat(x, 'g', -1, 64)
		if !strings.ContainsAny(s, ".e") {
			s += ".0"
		}
		return json.Number(s), nil
	case []byte:
		if doc, ok := decodeJSONB(x); ok {
			return doc, nil
		}
		return nil, errors.New("bangdb: JSON cannot hold BLOB values")
	}
	return nil, fmt.Errorf("bangdb: unsupported value %T in JSON", v)
}

// fromJSON converts a JSON value to an SQL value: containers become JSON
// text, booleans 1 and 0.
func fromJSON(v any) any {
	switch x := v.(type) {
	case bool:
		if x {
			return int64(1)
		}
		return int64(0)
	case json.Number:
		if !strings.ContainsAny(string(x), ".eE") {
			if n, err := strconv.ParseInt(string(x), 10, 64); err == nil {
				return n
			}
		}
		f, _ := strconv.ParseFloat(string(x), 64)
		return f
	case []any, *jsonObj:
		return jsonString(x)
	}
	return v
}

func jsonTypeName(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		if x {
			return "true"
		}
		return "false"
	case json.Number:
		if _, ok := fromJSON(x).(int64); ok {
			return "integer"
		}
		return "real"
	case string:
		return "text"
	case []any:
		return "array"
	}
	return "object"
}

// jsonDoc parses a JSON document argument; ok is false for NULL.
func jsonDoc(v any) (doc any, ok bool, err error) {
	switch x := v.(type) {
	case nil:
		return nil, false, nil
	case string:
		doc, err = parseJSON(x)
	case jsonText:
		doc, err = parseJSON(string(x))
	case []byte:
		if doc, ok = decodeJSONB(x); ok {
			return doc, true, nil
		}
		doc, err = parseJSON(string(x)) // JSON text in a BLOB, as in SQLite
	default:
		doc, err = toJSON(v) // a number is a valid JSON document
	}
	return doc, err == nil, err
}

// ---- paths ----

type pathStep struct {
	key     string
	isKey   bool
	idx     int64
	fromEnd bool // [#-n]: idx counts from the end; [#] is fromEnd with idx 0
}

func parsePath(p any) ([]pathStep, error) {
	s, ok := p.(string)
	if !ok {
		if t, isText := p.(jsonText); isText {
			s, ok = string(t), true
		}
	}
	if !ok || !strings.HasPrefix(s, "$") {
		return nil, fmt.Errorf("bangdb: bad JSON path: %s", formatPathArg(p))
	}
	bad := func() ([]pathStep, error) { return nil, fmt.Errorf("bangdb: bad JSON path: %q", s) }
	var steps []pathStep
	for i := 1; i < len(s); {
		switch s[i] {
		case '.':
			i++
			if i < len(s) && s[i] == '"' {
				j := strings.IndexByte(s[i+1:], '"')
				if j < 0 {
					return bad()
				}
				steps = append(steps, pathStep{key: s[i+1 : i+1+j], isKey: true})
				i += j + 2
				continue
			}
			j := i
			for j < len(s) && s[j] != '.' && s[j] != '[' {
				j++
			}
			if j == i {
				return bad()
			}
			steps = append(steps, pathStep{key: s[i:j], isKey: true})
			i = j
		case '[':
			j := strings.IndexByte(s[i:], ']')
			if j < 0 {
				return bad()
			}
			in := s[i+1 : i+j]
			st := pathStep{}
			if strings.HasPrefix(in, "#") {
				st.fromEnd = true
				in = strings.TrimSpace(in[1:])
				if in != "" {
					if in[0] != '-' {
						return bad()
					}
					in = strings.TrimSpace(in[1:])
				} else {
					in = "0"
				}
			}
			n, err := strconv.ParseInt(in, 10, 64)
			if err != nil || n < 0 {
				return bad()
			}
			st.idx = n
			steps = append(steps, st)
			i += j + 1
		default:
			return bad()
		}
	}
	return steps, nil
}

func formatPathArg(p any) string {
	if p == nil {
		return "NULL"
	}
	return fmt.Sprintf("%v", p)
}

// arrayIndex resolves an array step against an array of length n.
func (st pathStep) arrayIndex(n int) int64 {
	if st.fromEnd {
		return int64(n) - st.idx
	}
	return st.idx
}

func jsonLookup(doc any, steps []pathStep) (any, bool) {
	for _, st := range steps {
		switch x := doc.(type) {
		case *jsonObj:
			if !st.isKey {
				return nil, false
			}
			i := x.index(st.key)
			if i < 0 {
				return nil, false
			}
			doc = x.vals[i]
		case []any:
			if st.isKey {
				return nil, false
			}
			i := st.arrayIndex(len(x))
			if i < 0 || i >= int64(len(x)) {
				return nil, false
			}
			doc = x[i]
		default:
			return nil, false
		}
	}
	return doc, true
}

const (
	jsonSetMode     = iota // create or overwrite
	jsonInsertMode         // create only
	jsonReplaceMode        // overwrite only
	jsonArrayMode          // insert before an array element
)

// jsonEdit sets the value at steps in doc and returns the new document.
func jsonEdit(doc any, steps []pathStep, val any, mode int) any {
	if len(steps) == 0 {
		if mode == jsonInsertMode {
			return doc
		}
		return val
	}
	st, rest := steps[0], steps[1:]
	if mode == jsonArrayMode && len(rest) == 0 {
		x, ok := doc.([]any)
		if i := st.arrayIndex(len(x)); ok && i >= 0 && i < int64(len(x)) {
			x = append(x, nil)
			copy(x[i+1:], x[i:])
			x[i] = val
			return x
		}
	}
	// The value placed where nothing exists: rest creates nested containers.
	fresh := func() (any, bool) {
		if mode == jsonReplaceMode {
			return nil, false
		}
		var v any = val
		for i := len(rest) - 1; i >= 0; i-- {
			r := rest[i]
			switch {
			case r.isKey:
				v = &jsonObj{keys: []string{r.key}, vals: []any{v}}
			case r.idx == 0: // [0] or [#] of a new array
				v = []any{v}
			default:
				return nil, false
			}
		}
		return v, true
	}
	switch x := doc.(type) {
	case *jsonObj:
		if !st.isKey {
			return doc
		}
		if i := x.index(st.key); i >= 0 {
			x.vals[i] = jsonEdit(x.vals[i], rest, val, mode)
		} else if v, ok := fresh(); ok {
			x.keys, x.vals = append(x.keys, st.key), append(x.vals, v)
		}
	case []any:
		if st.isKey {
			return doc
		}
		i := st.arrayIndex(len(x))
		switch {
		case i >= 0 && i < int64(len(x)):
			x[i] = jsonEdit(x[i], rest, val, mode)
		case i == int64(len(x)):
			if v, ok := fresh(); ok {
				return append(x, v)
			}
		}
	}
	return doc
}

func jsonRemove(doc any, steps []pathStep) any {
	if len(steps) == 0 {
		return nil
	}
	parent, ok := jsonLookup(doc, steps[:len(steps)-1])
	if !ok {
		return doc
	}
	st := steps[len(steps)-1]
	switch x := parent.(type) {
	case *jsonObj:
		if i := x.index(st.key); st.isKey && i >= 0 {
			x.keys = append(x.keys[:i], x.keys[i+1:]...)
			x.vals = append(x.vals[:i], x.vals[i+1:]...)
		}
	case []any:
		if i := st.arrayIndex(len(x)); !st.isKey && i >= 0 && i < int64(len(x)) {
			x = append(x[:i], x[i+1:]...)
			if len(steps) == 1 {
				return x
			}
			// Store the shortened array back into its parent.
			return jsonEdit(doc, steps[:len(steps)-1], x, jsonReplaceMode)
		}
	}
	return doc
}

// ---- SQL functions ----

// jsonProducing reports whether e yields JSON text that a JSON constructor
// should embed as JSON rather than as a string.
func jsonProducing(e sql.Expr) bool {
	switch x := e.(type) {
	case *sql.Func:
		switch x.Name {
		case "JSON", "JSON_ARRAY", "JSON_OBJECT", "JSON_SET", "JSON_INSERT", "JSON_REPLACE",
			"JSON_REMOVE", "JSON_PATCH", "JSON_GROUP_ARRAY", "JSON_GROUP_OBJECT":
			return true
		}
	case *sql.Binary:
		return x.Op == "->"
	}
	return false
}

// jsonValueArg reports whether argument i of function name is a JSON value
// (as opposed to a document, path or key).
func jsonValueArg(name string, i int) bool {
	if rest, ok := strings.CutPrefix(name, "JSONB_"); ok {
		name = "JSON_" + rest
	}
	switch name {
	case "JSON_ARRAY", "JSON_GROUP_ARRAY":
		return true
	case "JSON_OBJECT", "JSON_GROUP_OBJECT":
		return i%2 == 1
	case "JSON_SET", "JSON_INSERT", "JSON_REPLACE", "JSON_ARRAY_INSERT":
		return i > 0 && i%2 == 0
	case "JSON_PATCH":
		return i == 1
	}
	return false
}

func asJSONText(fn evalFn) evalFn {
	return func(e *env) (any, error) {
		v, err := fn(e)
		if s, ok := v.(string); ok {
			return jsonText(s), err
		}
		return v, err
	}
}

func init() {
	for name, f := range map[string]scalarFunc{
		"JSON":              {1, 1, fnJSON, nil},
		"JSON_VALID":        {1, 2, fnJSONValid, nil},
		"JSON_TYPE":         {1, 2, fnJSONType, nil},
		"JSON_EXTRACT":      {2, -1, fnJSONExtract, nil},
		"JSON_ARRAY_LENGTH": {1, 2, fnJSONArrayLength, nil},
		"JSON_ARRAY":        {0, -1, fnJSONArray, nil},
		"JSON_OBJECT":       {0, -1, fnJSONObject, nil},
		"JSON_SET":          {1, -1, func(a []any) (any, error) { return fnJSONEdit(a, jsonSetMode) }, nil},
		"JSON_INSERT":       {1, -1, func(a []any) (any, error) { return fnJSONEdit(a, jsonInsertMode) }, nil},
		"JSON_REPLACE":      {1, -1, func(a []any) (any, error) { return fnJSONEdit(a, jsonReplaceMode) }, nil},
		"JSON_REMOVE":       {1, -1, fnJSONRemove, nil},
		"JSON_ARRAY_INSERT": {1, -1, func(a []any) (any, error) { return fnJSONEdit(a, jsonArrayMode) }, nil},
		"JSON_PRETTY":       {1, 2, fnJSONPretty, nil},
		"JSON_PATCH":        {2, 2, fnJSONPatch, nil},
		"JSON_QUOTE":        {1, 1, fnJSONQuote, nil},

		"JSON_ERROR_POSITION": {1, 1, fnJSONErrorPosition, nil},
	} {
		scalarFuncs[name] = f
	}
}

func fnJSON(a []any) (any, error) {
	doc, ok, err := jsonDoc(a[0])
	if !ok {
		return nil, err
	}
	return jsonString(doc), nil
}

// fnJSONValid is json_valid(x [, flags]). The flags say what is valid: 1 is
// JSON text, 2 JSON5 text (strict JSON here), 4 and 8 are JSONB.
func fnJSONValid(a []any) (any, error) {
	flags := int64(1)
	if len(a) == 2 {
		f, ok := a[1].(int64)
		if !ok || f < 1 || f > 15 {
			return nil, errors.New("bangdb: the flags of json_valid() must be between 1 and 15")
		}
		flags = f
	}
	if x, ok := a[0].([]byte); ok {
		if _, ok := decodeJSONB(x); ok {
			return boolVal(flags&12 != 0), nil
		}
		_, err := parseJSON(string(x))
		return boolVal(err == nil && flags&3 != 0), nil
	}
	if flags&3 == 0 && a[0] != nil {
		return int64(0), nil
	}
	switch x := a[0].(type) {
	case nil:
		return nil, nil
	case string:
		_, err := parseJSON(x)
		return boolVal(err == nil), nil
	case jsonText:
		return int64(1), nil
	case int64, float64:
		return int64(1), nil
	}
	return int64(0), nil
}

// jsonAt parses a[0] and looks up the optional path a[1].
func jsonAt(a []any) (any, bool, error) {
	doc, ok, err := jsonDoc(a[0])
	if !ok {
		return nil, false, err
	}
	if len(a) < 2 {
		return doc, true, nil
	}
	if a[1] == nil {
		return nil, false, nil
	}
	steps, err := parsePath(a[1])
	if err != nil {
		return nil, false, err
	}
	v, found := jsonLookup(doc, steps)
	return v, found, nil
}

func fnJSONType(a []any) (any, error) {
	v, ok, err := jsonAt(a)
	if !ok {
		return nil, err
	}
	return jsonTypeName(v), nil
}

func fnJSONArrayLength(a []any) (any, error) {
	v, ok, err := jsonAt(a)
	if !ok {
		return nil, err
	}
	if arr, isArr := v.([]any); isArr {
		return int64(len(arr)), nil
	}
	return int64(0), nil
}

func fnJSONExtract(a []any) (any, error) {
	doc, ok, err := jsonDoc(a[0])
	if !ok {
		return nil, err
	}
	var out []any
	for _, p := range a[1:] {
		if p == nil {
			return nil, nil
		}
		steps, err := parsePath(p)
		if err != nil {
			return nil, err
		}
		v, found := jsonLookup(doc, steps)
		if len(a) == 2 {
			if !found {
				return nil, nil
			}
			return fromJSON(v), nil
		}
		out = append(out, v) // missing paths become null
	}
	return jsonString(out), nil
}

// arrowPath turns the right operand of -> and ->> into a path: a full path
// ('$...'), an object label, or an array index (negative counts from the
// end).
func arrowPath(p any) ([]pathStep, error) {
	switch x := p.(type) {
	case string:
		if strings.HasPrefix(x, "$") {
			return parsePath(x)
		}
		return []pathStep{{key: x, isKey: true}}, nil
	case int64:
		if x < 0 {
			return []pathStep{{idx: -x, fromEnd: true}}, nil
		}
		return []pathStep{{idx: x}}, nil
	}
	return nil, fmt.Errorf("bangdb: bad JSON path: %s", formatPathArg(p))
}

// jsonArrow implements l -> r (asJSON) and l ->> r.
func jsonArrow(l, r any, asJSON bool) (any, error) {
	if l == nil || r == nil {
		return nil, nil
	}
	doc, ok, err := jsonDoc(l)
	if !ok {
		return nil, err
	}
	steps, err := arrowPath(r)
	if err != nil {
		return nil, err
	}
	v, found := jsonLookup(doc, steps)
	if !found {
		return nil, nil
	}
	if asJSON {
		return jsonString(v), nil
	}
	return fromJSON(v), nil
}

func fnJSONArray(a []any) (any, error) {
	arr := make([]any, len(a))
	for i, v := range a {
		j, err := toJSON(v)
		if err != nil {
			return nil, err
		}
		arr[i] = j
	}
	return jsonString(arr), nil
}

func fnJSONObject(a []any) (any, error) {
	if len(a)%2 != 0 {
		return nil, errors.New("bangdb: json_object() requires an even number of arguments")
	}
	obj := &jsonObj{}
	for i := 0; i < len(a); i += 2 {
		k, ok := a[i].(string)
		if !ok {
			return nil, errors.New("bangdb: json_object() labels must be TEXT")
		}
		v, err := toJSON(a[i+1])
		if err != nil {
			return nil, err
		}
		obj.keys, obj.vals = append(obj.keys, k), append(obj.vals, v)
	}
	return jsonString(obj), nil
}

func fnJSONEdit(a []any, mode int) (any, error) {
	if len(a)%2 != 1 {
		return nil, errors.New("bangdb: json_set(), json_insert(), json_replace() and json_array_insert() take a document and path/value pairs")
	}
	doc, ok, err := jsonDoc(a[0])
	if !ok {
		return nil, err
	}
	for i := 1; i < len(a); i += 2 {
		if a[i] == nil {
			return nil, nil
		}
		steps, err := parsePath(a[i])
		if err != nil {
			return nil, err
		}
		if mode == jsonArrayMode && (len(steps) == 0 || steps[len(steps)-1].isKey) {
			return nil, fmt.Errorf("bangdb: json_array_insert: not an array element: %v", a[i])
		}
		v, err := toJSON(a[i+1])
		if err != nil {
			return nil, err
		}
		doc = jsonEdit(doc, steps, v, mode)
	}
	return jsonString(doc), nil
}

func fnJSONRemove(a []any) (any, error) {
	doc, ok, err := jsonDoc(a[0])
	if !ok {
		return nil, err
	}
	for _, p := range a[1:] {
		if p == nil {
			return nil, nil
		}
		steps, err := parsePath(p)
		if err != nil {
			return nil, err
		}
		if len(steps) == 0 {
			return nil, nil
		}
		doc = jsonRemove(doc, steps)
	}
	return jsonString(doc), nil
}

// fnJSONPatch applies an RFC 7396 merge patch.
func fnJSONPatch(a []any) (any, error) {
	doc, ok, err := jsonDoc(a[0])
	if !ok {
		return nil, err
	}
	patch, ok, err := jsonDoc(a[1])
	if !ok {
		return nil, err
	}
	return jsonString(mergePatch(doc, patch)), nil
}

func mergePatch(target, patch any) any {
	p, ok := patch.(*jsonObj)
	if !ok {
		return patch
	}
	t, ok := target.(*jsonObj)
	if !ok {
		t = &jsonObj{}
	}
	for i, k := range p.keys {
		j := t.index(k)
		switch {
		case p.vals[i] == nil:
			if j >= 0 {
				t.keys = append(t.keys[:j], t.keys[j+1:]...)
				t.vals = append(t.vals[:j], t.vals[j+1:]...)
			}
		case j >= 0:
			t.vals[j] = mergePatch(t.vals[j], p.vals[i])
		default:
			t.keys, t.vals = append(t.keys, k), append(t.vals, mergePatch(nil, p.vals[i]))
		}
	}
	return t
}

func fnJSONQuote(a []any) (any, error) {
	v, err := toJSON(a[0])
	if err != nil {
		return nil, err
	}
	return jsonString(v), nil
}

// ---- aggregates ----

// fnJSONPretty is json_pretty(x [, indent]): x with a line per element.
func fnJSONPretty(a []any) (any, error) {
	doc, ok, err := jsonDoc(a[0])
	if !ok {
		return nil, err
	}
	indent := "    "
	if len(a) == 2 && a[1] != nil {
		indent = value.ToString(a[1])
	}
	var b strings.Builder
	line := func(depth int) {
		b.WriteByte('\n')
		for ; depth > 0; depth-- {
			b.WriteString(indent)
		}
	}
	var write func(v any, depth int)
	write = func(v any, depth int) {
		switch x := v.(type) {
		case []any:
			if len(x) == 0 {
				b.WriteString("[]")
				return
			}
			b.WriteByte('[')
			for i, e := range x {
				if i > 0 {
					b.WriteByte(',')
				}
				line(depth + 1)
				write(e, depth+1)
			}
			line(depth)
			b.WriteByte(']')
		case *jsonObj:
			if len(x.keys) == 0 {
				b.WriteString("{}")
				return
			}
			b.WriteByte('{')
			for i, k := range x.keys {
				if i > 0 {
					b.WriteByte(',')
				}
				line(depth + 1)
				writeJSONString(&b, k)
				b.WriteString(": ")
				write(x.vals[i], depth+1)
			}
			line(depth)
			b.WriteByte('}')
		default:
			writeJSON(&b, v)
		}
	}
	write(doc, 0)
	return b.String(), nil
}

// fnJSONErrorPosition returns the position (in characters, from 1) of the
// first syntax error in a text, or 0 if it is valid JSON.
func fnJSONErrorPosition(a []any) (any, error) {
	if a[0] == nil {
		return nil, nil
	}
	s := value.ToString(a[0])
	if x, ok := a[0].([]byte); ok {
		if _, ok := decodeJSONB(x); ok {
			return int64(0), nil
		}
		s = string(x)
	}
	var raw json.RawMessage
	err := json.Unmarshal([]byte(s), &raw)
	if err == nil {
		return int64(0), nil
	}
	pos := len(s) + 1 // the text ends too early
	var se *json.SyntaxError
	if errors.As(err, &se) && se.Offset > 0 && se.Error() != "unexpected end of JSON input" {
		pos = int(se.Offset)
	}
	return int64(utf8.RuneCountInString(s[:pos-1]) + 1), nil
}
