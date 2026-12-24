package pager

import (
	"bytes"
	"math/rand"
	"path/filepath"
	"testing"
)

// TestMarks runs random changes with nested marks and statement savepoints
// against a model that copies the whole state, with and without spilling.
func TestMarks(t *testing.T) {
	for seed := int64(0); seed < 40; seed++ {
		rng := rand.New(rand.NewSource(seed))
		p, err := Open(filepath.Join(t.TempDir(), "a.db"))
		if err != nil {
			t.Fatal(err)
		}
		if seed%2 == 1 {
			p.SetSpill(t.TempDir(), 5)
		}
		v := p.NewView()
		const pages = 12
		var nos []uint32
		type state struct {
			page map[uint32]byte
			obj  map[uint32]int
			meta uint32
		}
		cur := state{map[uint32]byte{}, map[uint32]int{}, 0}
		for i := 0; i < pages; i++ {
			pg, _ := v.Alloc()
			nos = append(nos, pg)
			cur.page[pg] = 0
		}
		copyOf := func(s state) state {
			c := state{map[uint32]byte{}, map[uint32]int{}, s.meta}
			for k, v := range s.page {
				c.page[k] = v
			}
			for k, v := range s.obj {
				c.obj[k] = v
			}
			return c
		}
		var marks []state
		for step := 0; step < 400; step++ {
			switch op := rng.Intn(20); {
			case op == 0:
				if n := v.Mark(); n != len(marks) {
					t.Fatalf("mark %d, want %d", n, len(marks))
				}
				marks = append(marks, copyOf(cur))
			case op == 1 && len(marks) > 0:
				n := rng.Intn(len(marks))
				v.RestoreMark(n)
				cur, marks = copyOf(marks[n]), marks[:n+1]
			case op == 2 && len(marks) > 0:
				n := rng.Intn(len(marks))
				v.ReleaseMark(n)
				marks = marks[:n]
			default: // a statement
				sp := v.Savepoint()
				before := copyOf(cur)
				for k := rng.Intn(6); k >= 0; k-- {
					pg, b := nos[rng.Intn(pages)], byte(rng.Intn(255)+1)
					v.Write(pg, page(b))
					cur.page[pg] = b
					id, o := uint32(rng.Intn(4)), rng.Int()
					v.SetObj(id, o)
					cur.obj[id] = o
					cur.meta = rng.Uint32()
					v.SetMeta(5, cur.meta)
					if err := v.SpillPoint(); err != nil {
						t.Fatal(err)
					}
				}
				if rng.Intn(3) == 0 {
					v.Restore(sp)
					cur = before
				}
			}
			for pg, b := range cur.page {
				got, err := v.Read(pg)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got[:PageSize-16], page(b)[:PageSize-16]) {
					t.Fatalf("seed %d step %d: page %d holds %d, want %d", seed, step, pg, got[0], b)
				}
			}
			for id := uint32(0); id < 4; id++ {
				want, ok := cur.obj[id]
				if got := v.Obj(id); ok && got != want || !ok && got != nil {
					t.Fatalf("seed %d step %d: slot %d holds %v, want %v", seed, step, id, got, want)
				}
			}
			if v.Meta(5) != cur.meta {
				t.Fatalf("seed %d step %d: meta %d, want %d", seed, step, v.Meta(5), cur.meta)
			}
		}
		v.Discard()
		p.Close()
	}
}
