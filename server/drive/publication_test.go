package drive

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Reference uses both complete tree walks and the original RawMessage
// envelope. Compare actual published bytes, including receipts and prior tree.
func fullPublication(c catalog, base *tree) ([]byte, error) {
	if c.Format == 3 {
		c.Live = difference(*base, c.Live)
		old := difference(*base, *c.Previous)
		c.Previous = &old
	}
	state, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{state, digest(state)})
}

func TestIncrementalPublication(t *testing.T) {
	s := fixture(t)
	seedBase(t, s)
	checkCatalog := func() {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(s.root, "catalog"))
		if err != nil {
			t.Fatal(err)
		}
		expected, err := fullPublication(s.state, s.base)
		if err != nil || !bytes.Equal(got, expected) {
			t.Fatalf("revision=%d unexpected publication: %v", s.state.Revision, err)
		}
		copied := transaction{catalog: s.state}
		copied.Live.Nodes = maps.Clone(s.state.Live.Nodes)
		copied.Live.Blocks = maps.Clone(s.state.Live.Blocks)
		copied.recount()
		for id, n := range s.state.Live.Nodes {
			if copied.Live.Nodes[id].Links != n.Links {
				t.Fatalf("wrong link count for %d", id)
			}
		}
	}
	apply := func(ops ...Operation) {
		t.Helper()
		rev := s.state.Revision
		body := mutation(fmt.Sprintf("change-%d", rev), rev, ops...)
		receipt := check[Receipt](t, s, mutations, body)
		if check[Receipt](t, s, mutations, body) != receipt {
			t.Fatal("replay mismatch")
		}
		checkCatalog()
	}
	checkCatalog()
	apply(Operation{Kind: "mkdir", Path: "/new"}, Operation{Kind: "mkdir", Path: "/new/nested"}, Operation{Kind: "create", Path: "/new/nested/<a>&", Data: []byte("ok")}, Operation{Kind: "symlink", Path: "/alias", Target: "new/nested/<a>&"})
	apply(Operation{Kind: "link", Path: "/f0", To: "/link"})
	apply(Operation{Kind: "write", Path: "/link", Offset: blockSize + 1, Data: []byte("x")}, Operation{Kind: "setxattr", Path: "/f0", Key: "test", Data: []byte("ok")})
	s = reopen(t, s)
	apply(Operation{Kind: "truncate", Path: "/link", Size: 3})
	apply(Operation{Kind: "rename", Path: "/new", To: "/moved"}, Operation{Kind: "unlink", Path: "/f1"})
	apply(Operation{Kind: "create", Path: "/f1"}, Operation{Kind: "write", Path: "/f1", Data: []byte("reused name")})
	s.fault = func(stage string) error {
		if stage == "catalog-rename" {
			return syscall.ENOSPC
		}
		return nil
	}
	expectFailure(t, s, mutations, mutation("rejected", s.state.Revision, Operation{Kind: "mkdir", Path: "/reject"}), full)
	s.fault = nil
	checkCatalog()
	apply(Operation{Kind: "chmod", Path: "/moved", Mode: 0755})
	s = reopen(t, s)
	exact(t, s, "/f1", []byte("reused name"))
	exact(t, s, "/link", []byte("bas"))
	checkCatalog()
}

func BenchmarkPublication(b *testing.B) {
	base := tree{Paths: map[string]uint64{}, Nodes: map[uint64]Entry{}}
	for id := uint64(3); id < 11903; id++ {
		base.Nodes[id] = Entry{Inode: id, Kind: "file", Version: 1}
		base.Paths[fmt.Sprintf("/node_modules/package-%d/index.js", id)] = id
	}
	live := tree{Paths: base.Paths, Nodes: maps.Clone(base.Nodes)}
	live.Nodes[3] = Entry{Inode: 3, Kind: "file", Version: 2}
	prior := difference(base, base)
	s := Store{base: &base, liveDelta: &prior}
	next := catalog{Format: 3, Live: live, Previous: &base, Receipts: map[string]Receipt{}}
	for i := 0; i < 1300; i++ {
		id := fmt.Sprintf("%032d", i)
		next.Receipts[id] = Receipt{uint64(i + 1), digest([]byte(id)), id}
	}
	ops := []Operation{{Kind: "write", Path: "/node_modules/package-3/index.js"}}
	ref, _ := fullPublication(next, &base)
	got, _, err := s.encodePublication(next, &base, ops)
	if err != nil || !bytes.Equal(got, ref) {
		b.Fatal("publication mismatch")
	}
	b.Run("full", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := fullPublication(next, &base); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("incremental", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, _, err := s.encodePublication(next, &base, ops); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestPublicationBaselineRotation(t *testing.T) {
	s := fixture(t)
	seedBase(t, s)
	old := s.state.Base
	for i := 0; i < baseStride/64; i++ {
		var ops []Operation
		for j := 0; j < 64; j++ {
			ops = append(ops, Operation{Kind: "create", Path: fmt.Sprintf("/second%d", 64*i+j), Data: []byte("second")})
		}
		check[Receipt](t, s, mutations, mutation(fmt.Sprintf("rotate%d", i), s.state.Revision, ops...))
	}
	if s.state.Base == old {
		t.Fatal("expected baseline rotation")
	}
	for _, name := range []string{"/f9", "/second1"} {
		check[Receipt](t, s, mutations, mutation(fmt.Sprintf("edit%d", s.state.Revision), s.state.Revision, Operation{Kind: "replace", Path: name, Data: []byte("edited")}))
		got, err := os.ReadFile(filepath.Join(s.root, "catalog"))
		if err != nil {
			t.Fatal(err)
		}
		want, err := fullPublication(s.state, s.base)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatal("wrong rotated publication", err)
		}
		s = reopen(t, s)
		exact(t, s, name, []byte("edited"))
	}
}

func TestDirectoryLinkValidation(t *testing.T) {
	s := fixture(t)
	check[Receipt](t, s, mutations, mutation("nested", 0, Operation{Kind: "mkdir", Path: "/dir"}, Operation{Kind: "mkdir", Path: "/dir/sub"}))
	c := s.state
	if !c.Live.valid(c, nil) {
		t.Fatal("invalid starting tree")
	}
	c.Live.Nodes = maps.Clone(c.Live.Nodes)
	n := c.Live.Nodes[2]
	n.Links--
	c.Live.Nodes[2] = n
	if c.Live.valid(c, nil) {
		t.Fatal("accepted bad parent link count")
	}
}
