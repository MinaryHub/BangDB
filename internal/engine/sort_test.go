package engine

import (
	"math/rand"
	"slices"
	"testing"
)

func TestSortStable(t *testing.T) {
	type item struct{ key, pos int }
	rnd := rand.New(rand.NewSource(1))
	for n := 0; n < 200; n++ {
		for _, keys := range []int{1, 3, 1000} {
			s := make([]item, n)
			for i := range s {
				s[i] = item{rnd.Intn(keys), i}
			}
			if n%4 == 0 { // nearly sorted
				slices.SortFunc(s, func(a, b item) int { return a.key - b.key })
				if n > 0 {
					s[0], s[n-1] = s[n-1], s[0]
				}
				for i := range s {
					s[i].pos = i
				}
			}
			want := slices.Clone(s)
			slices.SortStableFunc(want, func(a, b item) int { return a.key - b.key })
			sortStable(s, func(a, b item) bool { return a.key < b.key })
			if !slices.Equal(s, want) {
				t.Fatalf("n = %d, %d keys: %v, want %v", n, keys, s, want)
			}
		}
	}
	calls := 0
	s := make([]int, 10000)
	for i := range s {
		s[i] = i / 3
	}
	sortStable(s, func(a, b int) bool { calls++; return a < b })
	if calls > len(s) {
		t.Errorf("sorted input: %d calls", calls)
	}
}
