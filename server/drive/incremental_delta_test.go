package drive

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"testing"
)

func privateLogTree(src tree) tree {
	return tree{Paths: maps.Clone(src.Paths), Nodes: maps.Clone(src.Nodes), Blocks: maps.Clone(src.Blocks)}
}

func TestLogDeltaPublication(t *testing.T) {
	s := fixture(t)
	v := int64(-7)
	batches := [][]Operation{
		{{Kind: "mkdir", Path: "/a"}, {Kind: "mkdir", Path: "/a/sub"}, {Kind: "create", Path: "/a/sub/file", CreateVerifier: []byte("abcdefgh"), Data: bytes.Repeat([]byte("b"), blockSize+1)}, {Kind: "setxattr", Path: "/a/sub/file", Key: "x", Data: []byte("value")}, {Kind: "symlink", Path: "/symlink", Target: "a/sub/file"}},
		{{Kind: "setattr", Path: "/a/sub/file", AccessedNs: &v, SetMtime: &v}},
		{{Kind: "write", Path: "/a/sub/file", Offset: blockSize - 1, Data: []byte("ABC")}},
		{{Kind: "write", Path: "/a/sub/file"}},
		{{Kind: "removexattr", Path: "/a/sub/file", Key: "x"}, {Kind: "chmod", Path: "/a/sub/file", Mode: 0600}},
		{{Kind: "link", Path: "/a/sub/file", To: "/link"}},
		{{Kind: "truncate", Path: "/link", Size: 2}},
		{{Kind: "replace", Path: "/link", Data: []byte("after")}, {Kind: "utimes", Path: "/a/sub/file", ModifiedNs: 7}},
		{{Kind: "rename", Path: "/a", To: "/moved"}},
		{{Kind: "rename", Path: "/link", To: "/alias"}},
		{{Kind: "unlink", Path: "/alias"}, {Kind: "unlink", Path: "/symlink"}, {Kind: "create", Path: "/dest"}},
		{{Kind: "rename", Path: "/moved/sub/file", To: "/dest"}, {Kind: "rmdir", Path: "/moved/sub"}},
		{{Kind: "mkdir", Path: "/moved/sub"}, {Kind: "rename", Path: "/moved", To: "/tmp"}, {Kind: "mkdir", Path: "/moved"}, {Kind: "rename", Path: "/tmp/sub", To: "/moved/sub"}, {Kind: "rmdir", Path: "/tmp"}},
		{{Kind: "unlink", Path: "/dest"}, {Kind: "rmdir", Path: "/moved/sub"}, {Kind: "rmdir", Path: "/moved"}},
	}
	recovered := privateLogTree(s.state.Live)
	for i, ops := range batches {
		previous := s.state.Live
		check[Receipt](t, s, mutations, mutation(fmt.Sprintf("step%d", i), uint64(i), ops...))
		current := s.state.Live
		want := difference(previous, current)
		got := logDelta(previous, current, ops)
		if !reflect.DeepEqual(want, got) || !reflect.DeepEqual(want, logDelta(previous, current, nil)) {
			t.Fatalf("delta %d mismatch: %+v vs %+v", i, got, want)
		}
		raw, err := json.Marshal(got)
		var wire tree
		if err != nil || json.Unmarshal(raw, &wire) != nil {
			t.Fatal("wire delta", i)
		}
		if err := applyLogDelta(&recovered, wire); err != nil {
			t.Fatalf("recover %d: %v", i, err)
		}
		if i == 1 {
			id := current.Paths["/a/sub/file"]
			e := wire.Nodes[id]
			e.Xattrs["x"][0]++
			e.CreateVerifier[0]++
			(*e.AccessedNs)++
			wire.Blocks[id][0] = "broken"
		}
		if !reflect.DeepEqual(recovered, current) {
			t.Fatalf("recovered %d differs %+v vs %+v", i, recovered, current)
		}
	}
}

func TestLogDeltaRejectWithoutMutation(t *testing.T) {
	s := fixture(t)
	check[Receipt](t, s, mutations, mutation("seed", 0, Operation{Kind: "mkdir", Path: "/d"}, Operation{Kind: "create", Path: "/d/file", Data: bytes.Repeat([]byte("d"), blockSize+1)}))
	live := s.state.Live
	id := live.Paths["/d/file"]
	for label, breakIt := range map[string]func(*tree){
		"missing paths":     func(d *tree) { d.Paths = nil },
		"root":              func(d *tree) { d.Paths["/"] = 0 },
		"invalid path":      func(d *tree) { d.Paths["/../out"] = id },
		"missing parent":    func(d *tree) { d.Paths["/d/file"] = 0; d.Paths["/gone/file"] = id },
		"orphan":            func(d *tree) { d.Paths["/d/file"] = 0 },
		"dangling":          func(d *tree) { d.Nodes[id] = Entry{} },
		"unknown name":      func(d *tree) { d.Paths["/unknown"] = 0 },
		"unknown inode":     func(d *tree) { d.Nodes[1234] = Entry{} },
		"partial tombstone": func(d *tree) { d.Nodes[id] = Entry{Kind: "file"}; d.Paths["/d/file"] = 0 },
		"mismatched inode":  func(d *tree) { d.Nodes[id+1] = live.Nodes[id] },
		"missing blocks":    func(d *tree) { d.Nodes[id] = live.Nodes[id] },
		"missing entry":     func(d *tree) { d.Blocks[id] = live.Blocks[id] },
		"invalid hash":      func(d *tree) { d.Nodes[id] = live.Nodes[id]; d.Blocks[id] = []string{"bad", "bad"} },
		"wrong links":       func(d *tree) { d.Paths["/alias"] = id },
		"invalid xattr": func(d *tree) {
			e := live.Nodes[id]
			e.Xattrs = nil
			e.Version++
			d.Nodes[id] = e
			d.Blocks[id] = live.Blocks[id]
		},
		"same version": func(d *tree) { e := live.Nodes[id]; e.Mode = 0; d.Nodes[id] = e; d.Blocks[id] = live.Blocks[id] },
	} {
		t.Run(label, func(t *testing.T) {
			d := difference(live, live)
			breakIt(&d)
			recovery := privateLogTree(live)
			if applyLogDelta(&recovery, d) != corrupt || !reflect.DeepEqual(recovery, live) {
				t.Fatal("accepted malformed log or changed tree")
			}
		})
	}
}

func BenchmarkLogDeltaWrite(b *testing.B) {
	base := tree{Paths: map[string]uint64{}, Nodes: map[uint64]Entry{}, Blocks: map[uint64][]string{}}
	for i := uint64(3); i < 10003; i++ {
		base.Paths[fmt.Sprintf("/file%d", i)] = i
		base.Nodes[i] = Entry{Inode: i, Kind: "file", Links: 1, Version: 1}
	}
	next := privateLogTree(base)
	e := base.Nodes[999]
	e.Version++
	next.Nodes[999] = e
	ops := []Operation{{Kind: "write", Path: "/file999"}}
	for _, bench := range []struct {
		name  string
		edits []Operation
	}{{"full", nil}, {"sparse", ops}} {
		b.Run(bench.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if d := logDelta(base, next, bench.edits); len(d.Nodes) != 1 || d.Nodes[999].Version != 2 {
					b.Fatal("missing changed entry")
				}
			}
		})
	}
}
