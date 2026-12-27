package nfs3

import (
	"bytes"
	"math/rand"
	"testing"
)

// Against a plain byte map: extents stay sorted, apart and exact.
func TestExtents(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for round := range 300 {
		var u unstableFile
		model := map[int]byte{}
		for range 40 {
			data := make([]byte, 1+rng.Intn(20))
			rng.Read(data)
			off := rng.Intn(120)
			sent := bytes.Clone(data)
			u.add(off, sent)
			clear(sent) // the request buffer is reused
			for i, c := range data {
				model[off+i] = c
			}
			last, n := -2, 0
			for _, x := range u.extents {
				if x.off <= last || len(x.data) == 0 {
					t.Fatal(round, "extents touch", u.extents)
				}
				for i, c := range x.data {
					if want, ok := model[x.off+i]; !ok || want != c {
						t.Fatal(round, "content at", x.off+i)
					}
				}
				last, n = x.end(), n+len(x.data)
			}
			if n != len(model) || n != u.size() {
				t.Fatal(round, "lost bytes", n, len(model))
			}
		}
	}
}
