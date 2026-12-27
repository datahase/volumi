package drive

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"testing"
)

// This models a reversible client operation, not a privileged trash endpoint.
// Only fresh synthetic stores are used. No host path is ever moved.
func trashRoot(t testing.TB) string {
	t.Helper()
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		t.Fatal(err)
	}
	id[6] = id[6]&15 | 64
	id[8] = id[8]&63 | 128
	return fmt.Sprintf("/.volumi-trash-%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func trashMove(id string, rev uint64, root string) []byte {
	return mutation(id, rev, Operation{Kind: "mkdir", Path: root, Mode: 0700}, Operation{Kind: "rename", Path: "/project", To: root + "/project"})
}

// Rename alone may replace an empty directory. Only an explicit missing
// destination at the inspected head permits the caller to send the restore.
// The POST pins that same revision, including if there is a concurrent edit.
// Require the identity of both the previously captured parent and item.
func trashUndo(t *testing.T, s *Store, root string, src, parent uint64, rev uint64) []byte {
	t.Helper()
	statAt := func(p string) string { return fmt.Sprintf("/v1/stat?path=%s&revision=%d", url.QueryEscape(p), rev) }
	if check[Entry](t, s, statAt(root+"/project"), nil).Inode != src || check[Entry](t, s, statAt("/"), nil).Inode != parent {
		return nil
	}
	w := request(s, statAt("/project"), nil)
	var problem struct{ Error string }
	if w.Code != 404 || json.Unmarshal(w.Body.Bytes(), &problem) != nil || problem.Error != "ENOENT" {
		return nil
	}
	return mutation("undo", rev, Operation{Kind: "rename", Path: root + "/project", To: "/project"})
}

func TestTrashRecoverable(t *testing.T) {
	const route = "/v1/mutations"
	root := trashRoot(t)
	s, err := CreateJournal(filepath.Join(t.TempDir(), "store"), fixtureQuota)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	data := []byte{'a', 0, 'b', 0}
	check[Receipt](t, s, route, mutation("setup", 0,
		Operation{Kind: "mkdir", Path: "/project"},
		Operation{Kind: "mkdir", Path: "/project/.git"},
		Operation{Kind: "create", Path: "/project/.git/file", Data: data, Mode: 0640},
		Operation{Kind: "link", Path: "/project/.git/file", To: "/outside"},
		Operation{Kind: "symlink", Path: "/project/link", Target: ".git/file"}))
	parent := stat(t, s, "/").Inode
	item := stat(t, s, "/project").Inode
	inode := stat(t, s, "/project/.git/file").Inode
	before := s.Status().Used
	move := trashMove("move", 1, root)
	receipt := check[Receipt](t, s, route, move)
	if receipt.Revision != 2 || receipt.ID != "move" || receipt.Digest != digest(move) {
		t.Fatal(receipt)
	}
	expectFailure(t, s, "/v1/stat?path=/project", nil, missing)
	if dir := stat(t, s, root); dir.Mode != 0700 || dir.Kind != "dir" {
		t.Fatal(dir)
	}
	verify := func(s *Store, base string) {
		t.Helper()
		if stat(t, s, base).Inode != item {
			t.Fatal("folder inode changed")
		}
		e := stat(t, s, base+"/.git/file")
		if e.Inode != inode || e.Links != 2 || e.Mode != 0640 || stat(t, s, "/outside").Inode != inode {
			t.Fatal("lost hardlink or mode")
		}
		if stat(t, s, base+"/link").Target != ".git/file" {
			t.Fatal("lost link target")
		}
		exact(t, s, base+"/.git/file", data)
		exact(t, s, "/outside", data)
	}
	verify(s, root+"/project")
	s = reopen(t, s)
	if got := check[Receipt](t, s, route, move); got != receipt || s.Status().Revision != 2 {
		t.Fatal("duplicate move")
	}
	verify(s, root+"/project")
	if trashUndo(t, s, root, item+1, parent, 2) != nil || trashUndo(t, s, root, item, parent+1, 2) != nil {
		t.Fatal("wrong inode accepted")
	}
	undo := trashUndo(t, s, root, item, parent, 2)
	if undo == nil {
		t.Fatal("missing undo")
	}
	restored := check[Receipt](t, s, route, undo)
	if restored.Revision != 3 || restored.Digest != digest(undo) {
		t.Fatal(restored)
	}
	s = reopen(t, s)
	if check[Receipt](t, s, route, undo) != restored || s.Status().Revision != 3 {
		t.Fatal("duplicate undo")
	}
	verify(s, "/project")
	if len(check[List](t, s, "/v1/list?path="+root, nil).Entries) != 0 {
		t.Fatal("expected empty trash container")
	}
	t.Logf("quota charge before %d after undo %d", before, s.Status().Used)
}

func TestTrashNoReplacement(t *testing.T) {
	const route = "/v1/mutations"
	s := fixture(t)
	root := trashRoot(t)
	check[Receipt](t, s, route, mutation("setup", 0, Operation{Kind: "mkdir", Path: "/project"}))
	item, parent := stat(t, s, "/project").Inode, stat(t, s, "/").Inode
	check[Receipt](t, s, route, trashMove("move", 1, root))
	undo := trashUndo(t, s, root, item, parent, 2)
	if undo == nil {
		t.Fatal("expected restore")
	}
	// A new empty directory would be silently overwritten by ordinary rename.
	check[Receipt](t, s, route, mutation("race", 2, Operation{Kind: "mkdir", Path: "/project"}))
	replacement := stat(t, s, "/project").Inode
	expectFailure(t, s, route, undo, stale)
	if trashUndo(t, s, root, item, parent, 3) != nil {
		t.Fatal("existing destination approved")
	}
	expectFailure(t, s, route, trashMove("collision", 3, root), exists)
	if s.Status().Revision != 3 || stat(t, s, "/project").Inode != replacement || stat(t, s, root+"/project").Inode != item {
		t.Fatal("partial change")
	}
}

func TestTrashFailedMovePreservesNamespace(t *testing.T) {
	const route = "/v1/mutations"
	s := fixture(t)
	root := trashRoot(t)
	// Moving deeper must not turn a previously escaping symlink into a visible one.
	check[Receipt](t, s, route, mutation("setup", 0, Operation{Kind: "mkdir", Path: "/project"}, Operation{Kind: "symlink", Path: "/project/opaque", Target: "../../x"}))
	before := s.Status()
	expectFailure(t, s, route, trashMove("move", 1, root), denied)
	if s.Status() != before || stat(t, s, "/project/opaque").Target != "../../x" {
		t.Fatal("partial failure")
	}
	expectFailure(t, s, "/v1/stat?path="+root, nil, missing)
	expectFailure(t, s, route+"/move", nil, missing)
}

// Each benchmark uses a new journal store. Setup and verification are outside
// the timed region. The recursive baseline creates corresponding directories,
// moves one leaf per request, then removes only its empty virtual source dirs.
// No network latency, Finder work, enumeration, or separate fsync RPC included.
func BenchmarkTrashFolder(b *testing.B) {
	for _, recursive := range []bool{true, false} {
		title := "one-mutation"
		if recursive {
			title = "recursive"
		}
		b.Run(title, func(b *testing.B) {
			b.StopTimer()
			const count = 128
			for iteration := 0; iteration < b.N; iteration++ {
				s, err := CreateJournal(filepath.Join(b.TempDir(), "store"), 32<<20)
				if err != nil {
					b.Fatal(err)
				}
				var rev uint64
				post := func(body []byte) {
					w := request(s, "/v1/mutations", body)
					var receipt Receipt
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt.Revision != rev+1 || receipt.Digest != digest(body) {
						b.Fatal(w.Code, w.Body.String())
					}
					rev++
				}
				submit := func(ops ...Operation) { post(mutation(fmt.Sprintf("m%d", rev), rev, ops...)) }
				submit(Operation{Kind: "mkdir", Path: "/project"}, Operation{Kind: "mkdir", Path: "/project/nested"})
				payload := bytes.Repeat([]byte{0, 1, 2, 3}, 256)
				var names []string
				var files []Operation
				for i := 0; i < count; i++ {
					p := fmt.Sprintf("/project/nested/f%03d", i)
					names = append(names, p)
					files = append(files, Operation{Kind: "create", Path: p, Data: payload})
					if len(files) == 32 {
						submit(files...)
						files = nil
					}
				}
				root := trashRoot(b)
				start := s.Status()
				b.StartTimer()
				if recursive {
					submit(Operation{Kind: "mkdir", Path: root, Mode: 0700})
					submit(Operation{Kind: "mkdir", Path: root + "/project"})
					submit(Operation{Kind: "mkdir", Path: root + "/project/nested"})
					for _, p := range names {
						submit(Operation{Kind: "rename", Path: p, To: root + p})
					}
					submit(Operation{Kind: "rmdir", Path: "/project/nested"})
					submit(Operation{Kind: "rmdir", Path: "/project"})
				} else {
					post(trashMove("move", rev, root))
				}
				b.StopTimer()
				end := s.Status()
				if _, found := s.state.Live.Paths["/project"]; found {
					b.Fatal("old path remains")
				}
				for _, p := range names {
					e := s.state.Live.Nodes[s.state.Live.Paths[root+p]]
					if e.Size != int64(len(payload)) || e.Hash != digest(payload) {
						b.Fatal("incorrect result")
					}
				}
				b.ReportMetric(float64(end.Revision-start.Revision), "requests/op")
				b.ReportMetric(float64(end.Used-start.Used), "charged-B/op")
				if err = s.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
