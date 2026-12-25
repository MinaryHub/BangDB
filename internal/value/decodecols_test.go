package value

import (
	"math/rand"
	"reflect"
	"testing"
)

func TestDecodeCols(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	vals := []any{nil, int64(0), int64(-1 << 40), 2.5, "", "text", []byte{}, []byte{0, 255}, Decimal{12345, 2}}
	for n := 0; n < 2000; n++ {
		row := make([]any, rnd.Intn(8))
		for i := range row {
			row[i] = vals[rnd.Intn(len(vals))]
		}
		data := EncodeRow(row)
		full, err := DecodeRow(data)
		if err != nil {
			t.Fatal(err)
		}
		want := make([]bool, rnd.Intn(10))
		dst, exp := make([]any, 10), make([]any, 10)
		for i := range dst {
			dst[i], exp[i] = "old", "old"
			if i < len(want) && rnd.Intn(2) == 0 {
				want[i] = true
				if i < len(full) {
					exp[i] = full[i]
				}
			}
		}
		got, err := DecodeCols(dst, data, want)
		if err != nil || got != len(row) || !reflect.DeepEqual(dst, exp) {
			t.Fatalf("%v, want %v: %d, %v, %v; expected %v", row, want, got, dst, err, exp)
		}
		for i := range want {
			want[i] = true
		}
		if len(want) >= len(row) {
			for cut := range data { // a cut record is an error, not a crash
				if _, err := DecodeCols(dst, data[:cut], want); err == nil {
					t.Fatalf("%v cut at %d: no error", row, cut)
				}
			}
		}
	}
}
