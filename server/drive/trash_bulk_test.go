package drive

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func trashBody(t *testing.T, m trashRequest) []byte {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestBulkTrash(t *testing.T) {
	const move, back, route = "/v1/trash", "/v1/trash/restore", "/v1/mutations"
	for name, create := range map[string]func(string, int64) (*Store, error){"plain": Open, "paged": CreatePaged, "journal": CreateJournal, "indexed": CreateIndexed} {
		t.Run(name, func(t *testing.T) {
			s, err := create(filepath.Join(t.TempDir(), "store"), fixtureQuota)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			check[Receipt](t, s, route, mutation("setup", 0,
				Operation{Kind: "mkdir", Path: "/a"}, Operation{Kind: "mkdir", Path: "/b"},
				Operation{Kind: "create", Path: "/a/same", Data: []byte("one")},
				Operation{Kind: "create", Path: "/b/same", Data: []byte("three")},
				Operation{Kind: "mkdir", Path: "/b/dir"},
				Operation{Kind: "create", Path: "/b/dir/in", Data: []byte("in")},
				Operation{Kind: "link", Path: "/b/dir/in", To: "/a/link"},
				Operation{Kind: "create", Path: "/keep"}))
			inode := stat(t, s, "/b/dir/in").Inode
			if list := check[trashList](t, s, move, nil); len(list.Items) != 0 || list.Items == nil {
				t.Fatal(list)
			}

			// One bad path stops the whole action.
			for _, tc := range []struct {
				path string
				want problem
			}{{"/none", missing}, {"/a/same", missing}, {"/", forbidden}, {"/b/../b", invalid}, {trashPrefix + "x", forbidden}} {
				expectFailure(t, s, move, trashBody(t, trashRequest{ID: "bad", ExpectedRevision: 1, Paths: []string{"/a/same", tc.path}}), tc.want)
			}
			if s.Status().Revision != 1 {
				t.Fatal("a refused action changed the drive")
			}
			expectFailure(t, s, move, trashBody(t, trashRequest{ID: "old", ExpectedRevision: 0, Paths: []string{"/a/same"}}), stale)
			expectFailure(t, s, move, []byte(`{"id":"x","expectedRevision":1,"paths":["/a"],"force":true}`), invalid)
			expectFailure(t, s, back, trashBody(t, trashRequest{ID: "x", ExpectedRevision: 1, Items: []trashRestore{{Path: "/keep", To: "/kept"}}}), invalid)

			body := trashBody(t, trashRequest{ID: "bulk", ExpectedRevision: 1, Paths: []string{"/a/same", "/b/same", "/b/dir"}})
			receipt := check[Receipt](t, s, move, body)
			s = reopen(t, s)
			if again := check[Receipt](t, s, move, body); again != receipt || receipt.Revision != 2 {
				t.Fatal("repeated request", again, receipt)
			}
			expectFailure(t, s, move, trashBody(t, trashRequest{ID: "bulk", ExpectedRevision: 1, Paths: []string{"/keep"}}), reused)
			expectFailure(t, s, "/v1/stat?path=/b/dir", nil, missing)
			list := check[trashList](t, s, move, nil)
			items := map[string]trashItem{}
			for _, item := range list.Items {
				items[item.Origin] = item
			}
			if len(items) != 3 || list.More || list.Revision != 2 || items["/b/dir"].Names != 2 || items["/b/dir"].Bytes != 2 || items["/b/dir"].Kind != "dir" || items["/b/same"].Bytes != 5 || items["/a/same"].TrashedNs == 0 {
				t.Fatalf("%+v", list)
			}
			exact(t, s, items["/a/same"].Path, []byte("one"))

			// A new item at the old place is never replaced, and nothing else moves either.
			check[Receipt](t, s, route, mutation("taken", 2, Operation{Kind: "mkdir", Path: "/b/dir"}))
			restore := []trashRestore{{Path: items["/a/same"].Path}, {Path: items["/b/dir"].Path}}
			expectFailure(t, s, back, trashBody(t, trashRequest{ID: "r1", ExpectedRevision: 3, Items: restore}), exists)
			expectFailure(t, s, "/v1/stat?path=/a/same", nil, missing)
			restore[1].To = "/b/restored"
			body = trashBody(t, trashRequest{ID: "r2", ExpectedRevision: 3, Items: restore})
			receipt = check[Receipt](t, s, back, body)
			s = reopen(t, s)
			if check[Receipt](t, s, back, body) != receipt {
				t.Fatal("repeated restore")
			}
			exact(t, s, "/a/same", []byte("one"))
			if e := stat(t, s, "/b/restored/in"); e.Inode != inode || e.Links != 2 || stat(t, s, "/a/link").Inode != inode {
				t.Fatal("lost identity", e)
			}
			if list = check[trashList](t, s, move, nil); len(list.Items) != 1 || list.Items[0].Origin != "/b/same" {
				t.Fatalf("%+v", list)
			}
		})
	}
}

// A restored folder can bring back a name that a later item in the same
// request also wants. The committed tree does not show that conflict.
func TestBulkRestoreNeverReplacesWithinRequest(t *testing.T) {
	s := fixture(t)
	check[Receipt](t, s, "/v1/mutations", mutation("setup", 0,
		Operation{Kind: "mkdir", Path: "/a"}, Operation{Kind: "create", Path: "/a/x", Data: []byte("first")}))
	check[Receipt](t, s, "/v1/trash", trashBody(t, trashRequest{ID: "one", ExpectedRevision: 1, Paths: []string{"/a/x"}}))
	check[Receipt](t, s, "/v1/mutations", mutation("again", 2, Operation{Kind: "create", Path: "/a/x", Data: []byte("second")}))
	check[Receipt](t, s, "/v1/trash", trashBody(t, trashRequest{ID: "two", ExpectedRevision: 3, Paths: []string{"/a"}}))
	list := check[trashList](t, s, "/v1/trash", nil)
	if len(list.Items) != 2 || list.Items[0].Origin != "/a" {
		t.Fatalf("%+v", list)
	}
	both := []trashRestore{{Path: list.Items[0].Path}, {Path: list.Items[1].Path}}
	expectFailure(t, s, "/v1/trash/restore", trashBody(t, trashRequest{ID: "both", ExpectedRevision: 4, Items: both}), exists)
	exact(t, s, list.Items[0].Path+"/x", []byte("second"))
	exact(t, s, list.Items[1].Path, []byte("first"))
}

func TestBulkTrashLimitsAndFaults(t *testing.T) {
	s := fixture(t)
	var ops []Operation
	var paths []string
	for i := range maxTrash + 1 {
		p := fmt.Sprintf("/f%d", i)
		ops, paths = append(ops, Operation{Kind: "create", Path: p}), append(paths, p)
	}
	check[Receipt](t, s, "/v1/mutations", mutation("setup", 0, ops...))
	expectFailure(t, s, "/v1/trash", trashBody(t, trashRequest{ID: "many", ExpectedRevision: 1, Paths: paths}), invalid)
	s.fault = func(stage string) error { return syscall.EIO }
	if w := request(s, "/v1/trash", trashBody(t, trashRequest{ID: "fault", ExpectedRevision: 1, Paths: paths[1:]})); w.Code == 200 {
		t.Fatal("reported success after a failed write")
	}
	s.fault = nil
	s = reopen(t, s)
	if len(check[trashList](t, s, "/v1/trash", nil).Items) != 0 || s.Status().Revision != 1 {
		t.Fatal("partial move")
	}
	check[Receipt](t, s, "/v1/trash", trashBody(t, trashRequest{ID: "fault", ExpectedRevision: 1, Paths: paths[1:]}))
	if n := len(check[trashList](t, s, "/v1/trash", nil).Items); n != maxTrash {
		t.Fatal(n)
	}
	long := "/" + strings.Repeat("n", 255)
	check[Receipt](t, s, "/v1/mutations", mutation("long", 2, Operation{Kind: "create", Path: long}))
	check[Receipt](t, s, "/v1/trash", trashBody(t, trashRequest{ID: "long1", ExpectedRevision: 3, Paths: []string{long}}))
}
