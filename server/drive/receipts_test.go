package drive

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestReceiptIndexPublication(t *testing.T) {
	s := fixture(t)
	verify := func() {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(s.root, "catalog"))
		if err != nil {
			t.Fatal(err)
		}
		want, err := fullPublication(s.state, s.base)
		if err != nil || !bytes.Equal(raw, want) || len(s.receipts.members) != len(s.state.Receipts) {
			t.Fatalf("catalog mismatch at %d: %v", s.state.Revision, err)
		}
	}
	ids := []string{"m", "a", "z", "_", strings.Repeat("a", 128), "A", "-", "Z"}
	for i, id := range ids {
		body := mutation(id, uint64(i), Operation{Kind: "create", Path: fmt.Sprintf("/f%d", i)})
		if i == 4 {
			s.fault = func(stage string) error {
				if stage == "catalog-rename" {
					return syscall.ENOSPC
				}
				return nil
			}
			expectFailure(t, s, mutations, body, full)
			s.fault = nil
			verify()
			expectFailure(t, s, mutations+"/"+id, nil, missing)
		}
		receipt := check[Receipt](t, s, mutations, body)
		verify()
		if i == 2 || i == 5 {
			s = reopen(t, s)
			verify()
		}
		if receipt != check[Receipt](t, s, mutations, body) {
			t.Fatal("replay changed receipt")
		}
		expectFailure(t, s, mutations, mutation(id, uint64(i), Operation{Kind: "create", Path: "/other"}), reused)
		verify()
	}
	body := mutation("ambiguous", s.state.Revision, Operation{Kind: "mkdir", Path: "/unknown"})
	s.fault = func(stage string) error {
		if stage == "catalog-directory" {
			return syscall.EIO
		}
		return nil
	}
	expectFailure(t, s, mutations, body, uncertain)
	if !s.frozen || len(s.receipts.members) != len(ids) || len(s.state.Receipts) != len(ids) {
		t.Fatal("advanced after uncertain result")
	}
	s = reopen(t, s)
	verify()
	if got := check[Receipt](t, s, mutations, body); got.ID != "ambiguous" || got.Revision != uint64(len(ids)+1) {
		t.Fatal(got)
	}
	check[Receipt](t, s, mutations, mutation("last", s.state.Revision, Operation{Kind: "mkdir", Path: "/last"}))
	verify()
}

func BenchmarkReceiptEncoding(b *testing.B) {
	const count = 30000
	prior := catalog{Revision: count + 1, Format: 3, Receipts: make(map[string]Receipt, count)}
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("%032d", 2*i)
		prior.Receipts[id] = Receipt{uint64(i + 1), digest([]byte(id)), id}
	}
	var idx receiptIndex
	if err := idx.rebuild(prior.Receipts); err != nil {
		b.Fatal(err)
	}
	added := Receipt{count + 1, digest([]byte("next")), fmt.Sprintf("%032d", count-1)}
	pos := count / 2
	ref := prior
	ref.Receipts = maps.Clone(prior.Receipts)
	ref.Receipts[added.ID] = added
	canonical, err := encodeCatalog(ref)
	if err != nil {
		b.Fatal(err)
	}
	indexed := func() ([]byte, error) {
		entry, err := member(added)
		if err != nil {
			return nil, err
		}
		return idx.encode(prior, pos, entry)
	}
	got, err := indexed()
	if err != nil || !bytes.Equal(got, canonical) {
		b.Fatal("encoding mismatch", err)
	}
	b.Run("scratch", func(b *testing.B) {
		var scratch []byte
		for i := 0; i < b.N; i++ {
			entry, err := member(added)
			if err != nil {
				b.Fatal(err)
			}
			scratch, err = idx.encodeInto(prior, pos, entry, scratch)
			if err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		if !bytes.Equal(scratch, canonical) {
			b.Fatal("reused encoding mismatch")
		}
	})
	b.Run("full", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := encodeCatalog(ref); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("indexed", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := indexed(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
