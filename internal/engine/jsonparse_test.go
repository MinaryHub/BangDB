package engine

import (
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
)

// stdJSON parses with encoding/json into the value model of parseJSON.
func stdJSON(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var value func() (any, error)
	value = func() (any, error) {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		d, ok := tok.(json.Delim)
		if !ok {
			return tok, nil
		}
		arr, obj := []any{}, &jsonObj{}
		for dec.More() {
			if d == '{' {
				k, err := dec.Token()
				if err != nil {
					return nil, err
				}
				obj.keys = append(obj.keys, k.(string))
			}
			v, err := value()
			if err != nil {
				return nil, err
			}
			if d == '{' {
				obj.vals = append(obj.vals, v)
			} else {
				arr = append(arr, v)
			}
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		if d == '{' {
			return obj, nil
		}
		return arr, nil
	}
	v, err := value()
	if err == nil {
		if _, err = dec.Token(); err == io.EOF {
			return v, nil
		}
		err = errMalformedJSON
	}
	return nil, err
}

// FuzzJSONText compares the parser with encoding/json: what is JSON must be
// read the same way, and the rest must be an error or marked as JSON5.
func FuzzJSONText(f *testing.F) {
	for _, s := range []string{`{"a":[1,-2.5e3,"x\n\u00e9\ud83d\ude00"],"b":{"c":null,"a":true}}`, `{a:1,'b':"x\'y",c:.5,d:0x1F,e:+3,f:-Infinity,g:[1,2,],}`,
		"/*x*/[NaN]//y\n", `["\x41\0\v\` + "\n" + `"]`, `[05]`, `[1e]`, `"\ud83d"`, `{"a":1,"a":2}`, "\"\xff\"", `[-0, 0.0, 1E+5]`, "\ufeff{ünï\u2028:1}", `[1,,2]`, `{"a"`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		v, extended, bad := scanJSON(s)
		if bad > len(s) {
			t.Fatalf("%q: error at %d", s, bad)
		}
		if valid := json.Valid([]byte(s)); valid != (bad < 0 && !extended) {
			t.Fatalf("%q: valid JSON: %v, got error at %d, JSON5 %v", s, valid, bad, extended)
		} else if valid {
			want, err := stdJSON(s)
			if err != nil {
				return // deeper than encoding/json's token reader goes
			}
			if !reflect.DeepEqual(v, want) {
				t.Fatalf("%q:\n got %#v\nwant %#v", s, v, want)
			}
		}
		if bad >= 0 {
			return
		}
		// The text written for the value is JSON and means the same.
		out := jsonString(v)
		again, extended, bad := scanJSON(out)
		if bad >= 0 || extended || !json.Valid([]byte(out)) {
			t.Fatalf("%q: written as %q", s, out)
		}
		if !reflect.DeepEqual(v, again) {
			t.Fatalf("%q: written as %q\n got %#v\nwant %#v", s, out, again, v)
		}
	})
}

func TestJSONDepth(t *testing.T) {
	deep := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }
	if _, err := parseJSON(deep(maxJSONDepth)); err != nil {
		t.Error(err)
	}
	if _, err := parseJSON(deep(maxJSONDepth + 1)); err == nil {
		t.Error("no limit")
	}
	if _, err := parseJSON(strings.Repeat(`{"a":[`, 1<<20)); err == nil {
		t.Error("no limit")
	}
}

func BenchmarkParseJSON(b *testing.B) {
	doc := `{"id": 12345, "name": "Some Name", "tags": ["a", "bb", "ccc"], "price": 12.50, "nested": {"x": 1, "y": [1, 2, 3, 4], "ok": true, "none": null}, "text": "with \"quotes\" and \u00e9"}`
	b.Run("own", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := parseJSON(doc); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("std", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := stdJSON(doc); err != nil {
				b.Fatal(err)
			}
		}
	})
}
