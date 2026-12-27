package drive

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

const fixtureQuota = 8 << 20

func fixture(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "store"), fixtureQuota)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func reopen(t *testing.T, s *Store) *Store {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenExisting(s.root, fixtureQuota)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func request(s *Store, url string, body []byte) *httptest.ResponseRecorder {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(method, url, bytes.NewReader(body)))
	return w
}

func check[T any](t *testing.T, s *Store, url string, body []byte) T {
	t.Helper()
	w := request(s, url, body)
	var result T
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("%s: HTTP %d, %s", url, w.Code, w.Body.String())
	}
	return result
}

func expectFailure(t *testing.T, s *Store, url string, body []byte, expected problem) {
	t.Helper()
	w := request(s, url, body)
	var result struct{ Error problem }
	if w.Code < 400 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Error != expected {
		t.Fatalf("%s: HTTP %d, %s, expected %s", url, w.Code, w.Body.String(), expected)
	}
}

func mutation(id string, rev uint64, ops ...Operation) []byte {
	data, err := json.Marshal(Mutation{id, rev, ops})
	if err != nil {
		panic(err)
	}
	return data
}

func stat(t *testing.T, s *Store, p string) Entry {
	t.Helper()
	return check[Entry](t, s, "/v1/stat?path="+p, nil)
}

func exact(t *testing.T, s *Store, p string, expected []byte) {
	t.Helper()
	e := stat(t, s, p)
	if e.Path != p || e.Hash != digest(expected) || e.Size != int64(len(expected)) {
		t.Fatalf("unexpected metadata at %s: %+v", p, e)
	}
	url := fmt.Sprintf("/v1/read?path=%s&inode=%d&version=%d&length=%d&offset=", p, e.Inode, e.Version, len(expected)+1)
	read := check[Range](t, s, url+"0", nil)
	if !bytes.Equal(read.Data, expected) || read.Hash != e.Hash || !read.EOF || read.Version != e.Version {
		t.Fatalf("incorrect range %+v", read)
	}
	end := check[Range](t, s, url+fmt.Sprint(e.Size), nil)
	if end.Data == nil || len(end.Data) != 0 || !end.EOF || end.Hash != digest(nil) {
		t.Fatalf("EOF %+v", end)
	}
}

const mutations = "/v1/mutations"

func TestHierarchyRangesAndReceipts(t *testing.T) {
	s := fixture(t)
	first := mutation("seed", 0,
		Operation{Kind: "mkdir", Path: "/d"},
		Operation{Kind: "mkdir", Path: "/d/child"},
		Operation{Kind: "create", Path: "/d/child/file", Data: []byte("abc")},
		Operation{Kind: "link", Path: "/d/child/file", To: "/other"},
		Operation{Kind: "symlink", Path: "/d/opaque", Target: "../../outside"},
		Operation{Kind: "create", Path: "/empty"})
	receipt := check[Receipt](t, s, mutations, first)
	if receipt != (Receipt{1, digest(first), "seed"}) {
		t.Fatal(receipt)
	}
	id := stat(t, s, "/other").Inode
	if e := stat(t, s, "/d/child/file"); e.Inode != id || e.Links != 2 || e.Version != 1 {
		t.Fatal(e)
	}
	if e := stat(t, s, "/d/opaque"); e.Target != "../../outside" || e.Kind != "symlink" {
		t.Fatal(e)
	}
	exact(t, s, "/empty", nil)
	exact(t, s, "/other", []byte("abc"))
	page := check[List](t, s, "/v1/list?path=/d", nil)
	if page.Revision != 1 || len(page.Entries) != 2 || page.Entries[0].Path != "/d/child" || page.Entries[1].Path != "/d/opaque" {
		t.Fatal(page)
	}
	check[Receipt](t, s, mutations, mutation("edit", 1,
		Operation{Kind: "rename", Path: "/d", To: "/moved"},
		Operation{Kind: "write", Path: "/other", Offset: 5, Data: []byte("Z")},
		Operation{Kind: "chmod", Path: "/moved/child/file", Mode: 0751},
		Operation{Kind: "setxattr", Path: "/other", Key: "user.attr", Data: []byte{0, 255}},
		Operation{Kind: "utimes", Path: "/other", ModifiedNs: 12345}))
	s = reopen(t, s)
	if got := check[Receipt](t, s, mutations, first); got != receipt {
		t.Fatal("duplicate changed receipt")
	}
	if got := check[Receipt](t, s, mutations+"/seed", nil); got != receipt {
		t.Fatal("lookup changed receipt")
	}
	if got := s.Status(); got.Revision != 2 || got.Used <= 6 || got.Quota != fixtureQuota {
		t.Fatal(got)
	}
	if e := stat(t, s, "/other"); e.Inode != id || e.Version != 2 || e.Links != 2 || e.Mode != 0751 || e.ModifiedNs != 12345 || !bytes.Equal(e.Xattrs["user.attr"], []byte{0, 255}) {
		t.Fatal(e)
	}
	exact(t, s, "/moved/child/file", []byte("abc\x00\x00Z"))
	partial := check[Range](t, s, fmt.Sprintf("/v1/read?path=/other&offset=1&length=3&version=2&inode=%d", id), nil)
	if partial.EOF || string(partial.Data) != "bc\x00" || partial.Hash != digest([]byte("bc\x00")) {
		t.Fatal(partial)
	}
	expectFailure(t, s, fmt.Sprintf("/v1/read?path=/other&offset=0&length=4&version=1&inode=%d", id), nil, stale)
	expectFailure(t, s, "/v1/list?path=/&revision=0", nil, stale)
	expectFailure(t, s, mutations, append(first, ' '), reused)
	expectFailure(t, s, mutations, mutation("stale", 1, Operation{Kind: "unlink", Path: "/other"}), stale)
	check[Receipt](t, s, mutations, mutation("finish", 2,
		Operation{Kind: "unlink", Path: "/other"},
		Operation{Kind: "truncate", Path: "/moved/child/file", Size: 1},
		Operation{Kind: "removexattr", Path: "/moved/child/file", Key: "user.attr"},
		Operation{Kind: "rename", Path: "/moved/child/file", To: "/empty"},
		Operation{Kind: "rmdir", Path: "/moved/child"}))
	s = reopen(t, s)
	exact(t, s, "/empty", []byte("a"))
	if e := stat(t, s, "/empty"); e.Inode != id || e.Links != 1 || len(e.Xattrs) != 0 {
		t.Fatal(e)
	}
	expectFailure(t, s, "/v1/stat?path=/other", nil, missing)
}

func TestInvalidBatchesAreInvisible(t *testing.T) {
	s := fixture(t)
	check[Receipt](t, s, mutations, mutation("seed", 0,
		Operation{Kind: "mkdir", Path: "/a"}, Operation{Kind: "mkdir", Path: "/b"},
		Operation{Kind: "create", Path: "/b/file", Data: []byte("old")},
		Operation{Kind: "symlink", Path: "/link", Target: "/a"}))
	before := s.Status()
	for i, tc := range []struct {
		op   Operation
		want problem
	}{
		{Operation{Kind: "create", Path: "/../out"}, invalid},
		{Operation{Kind: "create", Path: "/a//b"}, invalid},
		{Operation{Kind: "create", Path: "/link/no-follow"}, notDir},
		{Operation{Kind: "create", Path: "/b/file/x"}, notDir},
		{Operation{Kind: "rename", Path: "/a", To: "/a/child"}, invalid},
		{Operation{Kind: "rename", Path: "/a", To: "/b"}, nonempty},
		{Operation{Kind: "rename", Path: "/a", To: "/b/file"}, notDir},
		{Operation{Kind: "rename", Path: "/b/file", To: "/a"}, isDir},
		{Operation{Kind: "rmdir", Path: "/b"}, nonempty},
		{Operation{Kind: "link", Path: "/b", To: "/c"}, forbidden},
		{Operation{Kind: "write", Path: "/b/file", Offset: MaxFile, Data: []byte{1}}, tooBig},
		{Operation{Kind: "truncate", Path: "/b/file", Size: -1}, invalid},
	} {
		id := fmt.Sprintf("bad%d", i)
		body := mutation(id, 1, Operation{Kind: "replace", Path: "/b/file", Data: []byte("new")}, tc.op)
		expectFailure(t, s, mutations, body, tc.want)
		expectFailure(t, s, mutations+"/"+id, nil, missing)
		if s.Status() != before {
			t.Fatal("failed batch affected state", i)
		}
		exact(t, s, "/b/file", []byte("old"))
	}
	check[Receipt](t, s, mutations, mutation("same", 1, Operation{Kind: "rename", Path: "/b/file", To: "/b/file"}))
	exact(t, s, "/b/file", []byte("old"))
}

func TestQuotaAndPrivateRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	if _, err := OpenExisting(root, fixtureQuota); err == nil {
		t.Fatal("initialized missing root")
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	s, err := Open(root, 8192)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := OpenExisting(root, 8192); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal(err)
	}
	before := s.Status()
	expectFailure(t, s, mutations, mutation("big", 0, Operation{Kind: "create", Path: "/large", Data: make([]byte, 8192)}), full)
	if before != s.Status() {
		t.Fatal("quota failure changed store")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenExisting(root, 16384); err == nil {
		t.Fatal("quota changed")
	}
	other := t.TempDir()
	marker := filepath.Join(other, "foreign")
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(other, fixtureQuota); err == nil {
		t.Fatal("adopted foreign directory")
	}
	link := filepath.Join(root, "pending")
	if err := os.Symlink(marker, link); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenExisting(root, 8192); err == nil {
		t.Fatal("followed link")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatal("foreign file changed")
	}
}

func TestPublicationBoundaries(t *testing.T) {
	for _, stage := range []string{"blob-sync", "blob-rename", "blob-directory", "catalog-sync", "catalog-rename", "catalog-directory"} {
		t.Run(stage, func(t *testing.T) {
			s := fixture(t)
			check[Receipt](t, s, mutations, mutation("seed", 0, Operation{Kind: "create", Path: "/file", Data: []byte("old")}))
			body := mutation("change", 1, Operation{Kind: "replace", Path: "/file", Data: []byte("new")})
			s.fault = func(point string) error {
				if point == stage {
					return syscall.ENOSPC
				}
				return nil
			}
			if stage == "catalog-directory" || stage == "blob-directory" {
				expectFailure(t, s, mutations, body, uncertain)
				expectFailure(t, s, "/v1/status", nil, uncertain)
				expectFailure(t, s, recoverURL, nil, uncertain)
			} else {
				expectFailure(t, s, mutations, body, full)
			}
			s = reopen(t, s)
			if stage == "catalog-directory" {
				exact(t, s, "/file", []byte("new"))
				if got := check[Receipt](t, s, mutations+"/change", nil); got.Digest != digest(body) {
					t.Fatal(got)
				}
			} else {
				exact(t, s, "/file", []byte("old"))
				expectFailure(t, s, mutations+"/change", nil, missing)
			}
			if got := check[Receipt](t, s, mutations, body); got.Revision != 2 || got.Digest != digest(body) {
				t.Fatal(got)
			}
			exact(t, s, "/file", []byte("new"))
		})
	}
}

func TestConcurrentWriters(t *testing.T) {
	s := fixture(t)
	for rev := 0; rev < 2; rev++ {
		outcomes := make(chan int, 16)
		var group sync.WaitGroup
		for i := 0; i < 16; i++ {
			group.Add(1)
			go func(i int) {
				defer group.Done()
				id := fmt.Sprint(i)
				if rev == 1 {
					id = "duplicate"
				}
				body := mutation(id, uint64(rev), Operation{Kind: "create", Path: "/" + id})
				outcomes <- request(s, mutations, body).Code
			}(i)
		}
		group.Wait()
		close(outcomes)
		successes := 0
		for code := range outcomes {
			switch code {
			case 200:
				successes++
			case 409:
			default:
				t.Fatal(code)
			}
		}
		if rev == 0 && successes != 1 || rev == 1 && successes != 16 || s.Status().Revision != uint64(rev+1) {
			t.Fatal(successes, s.Status())
		}
	}
}

func TestOwnerAccessAndRenameIsolation(t *testing.T) {
	s := fixture(t)
	check[Receipt](t, s, mutations, mutation("setup", 0,
		Operation{Kind: "mkdir", Path: "/tree"},
		Operation{Kind: "mkdir", Path: "/tree/sub"},
		Operation{Kind: "create", Path: "/tree/sub/file", Mode: 0400, Data: []byte("old")},
		Operation{Kind: "create", Path: "/dest", Data: []byte("winner")},
		Operation{Kind: "chmod", Path: "/tree/sub", Mode: 0500}))
	before := stat(t, s, "/tree/sub/file")
	for _, op := range []Operation{
		{Kind: "write", Path: before.Path, Data: []byte("X")},
		{Kind: "replace", Path: before.Path, Data: []byte("X")},
		{Kind: "setxattr", Path: before.Path, Key: "key", Data: []byte("X")},
		{Kind: "unlink", Path: before.Path},
		{Kind: "rename", Path: "/dest", To: before.Path},
		{Kind: "rename", Path: before.Path, To: "/dest"},
		{Kind: "link", Path: "/dest", To: "/tree/sub/alias"},
		{Kind: "create", Path: "/tree/sub/new"},
	} {
		expectFailure(t, s, mutations, mutation("deny", 1, op), denied)
	}
	exact(t, s, before.Path, []byte("old"))
	exact(t, s, "/dest", []byte("winner"))
	check[Receipt](t, s, mutations, mutation("lock", 1,
		Operation{Kind: "chmod", Path: before.Path, Mode: 0200},
		Operation{Kind: "chmod", Path: "/tree", Mode: 0}))
	expectFailure(t, s, "/v1/list?path=/tree", nil, denied)
	expectFailure(t, s, "/v1/stat?path="+before.Path, nil, denied)
	expectFailure(t, s, mutations, mutation("deny", 2, Operation{Kind: "chmod", Path: before.Path, Mode: 0600}), denied)
	check[Receipt](t, s, mutations, mutation("search", 2,
		Operation{Kind: "chmod", Path: "/tree", Mode: 0100},
		Operation{Kind: "chmod", Path: "/tree/sub", Mode: 0700}))
	expectFailure(t, s, "/v1/list?path=/tree", nil, denied)
	expectFailure(t, s, fmt.Sprintf("/v1/read?path=%s&offset=0&length=3&version=2&inode=%d", before.Path, before.Inode), nil, denied)
	check[Receipt](t, s, mutations, mutation("read", 3, Operation{Kind: "chmod", Path: before.Path, Mode: 0600}))
	overwrite := Operation{Kind: "rename", Path: before.Path, To: "/dest"}
	expectFailure(t, s, mutations, mutation("partial", 4, overwrite, Operation{Kind: "unlink", Path: "/missing"}), missing)
	s = reopen(t, s)
	exact(t, s, before.Path, []byte("old"))
	exact(t, s, "/dest", []byte("winner"))
	check[Receipt](t, s, mutations, mutation("publish", 4, overwrite))
	s = reopen(t, s)
	exact(t, s, "/dest", []byte("old"))
	if stat(t, s, "/dest").Inode != before.Inode {
		t.Fatal("rename lost source inode")
	}
	expectFailure(t, s, "/v1/stat?path="+before.Path, nil, missing)
}

func TestRangeRejectsReplacedInodeAtSameVersion(t *testing.T) {
	s := fixture(t)
	check[Receipt](t, s, mutations, mutation("pair", 0,
		Operation{Kind: "create", Path: "/source", Data: []byte("new")},
		Operation{Kind: "create", Path: "/dest", Data: []byte("old")}))
	old, source := stat(t, s, "/dest"), stat(t, s, "/source")
	if old.Version != source.Version || old.Inode == source.Inode {
		t.Fatal("expected separate inodes created in the same revision")
	}
	base := fmt.Sprintf("/v1/read?path=/dest&version=%d&offset=0&length=3", old.Version)
	cached := fmt.Sprintf("%s&inode=%d", base, old.Inode)
	if got := check[Range](t, s, cached, nil); string(got.Data) != "old" {
		t.Fatalf("initial bytes = %q", got.Data)
	}
	for _, suffix := range []string{"", "&inode=", "&inode=0", "&inode=invalid", "&inode=3&inode=4"} {
		expectFailure(t, s, base+suffix, nil, invalid)
	}
	check[Receipt](t, s, mutations, mutation("rename", 1,
		Operation{Kind: "rename", Path: "/source", To: "/dest"}))
	for attempt := 0; attempt < 2; attempt++ {
		if attempt == 1 {
			s = reopen(t, s)
		}
		current := stat(t, s, "/dest")
		if current.Version != old.Version || current.Inode != source.Inode {
			t.Fatalf("unexpected replacement identity: %+v", current)
		}
		expectFailure(t, s, cached, nil, stale)
		exact(t, s, "/dest", []byte("new"))
	}
}

func TestVolumeStatusAvailability(t *testing.T) {
	s := fixture(t)
	before := s.Status()
	got := check[volumeStatus](t, s, "/v1/status", nil)
	if got.Status != before || got.ServerAvailableBytes == nil {
		t.Fatalf("expected separate server and workspace values, got %+v", got)
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(s.root, &fs); err != nil {
		t.Fatal(err)
	}
	// Free space can change between calls. The response must use the
	// filesystem's units and fit within its physical block count.
	if *got.ServerAvailableBytes%uint64(fs.Bsize) != 0 || *got.ServerAvailableBytes/uint64(fs.Bsize) > uint64(fs.Blocks) {
		t.Fatal("invalid filesystem space")
	}
	for _, c := range []struct{ blocks, size, want uint64 }{{0, 4096, 0}, {7, 4096, 28672}, {1 << 30, 16384, 1 << 44}} {
		n := availableBytes(c.blocks, c.size)
		if n == nil || *n != c.want {
			t.Fatal("incorrect conversion", c)
		}
	}
	if availableBytes(1, 0) != nil || availableBytes(^uint64(0), 4096) != nil {
		t.Fatal("invalid size reported as free space")
	}
	b, err := json.Marshal(volumeStatus{Status: before, ServerAvailableBytes: availableBytes(0, 4096)})
	if err != nil || !bytes.Contains(b, []byte(`"serverAvailableBytes":0`)) {
		t.Fatal("full disk omitted")
	}
	// Isolate the failed syscall from the live fixture's actual lock.
	f, err := os.Open(s.root)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	simulated := Store{lock: f, state: s.state, used: s.used}
	got = simulated.volumeStatusLocked()
	b, err = json.Marshal(got)
	if err != nil || got.Status != before || bytes.Contains(b, []byte("serverAvailableBytes")) {
		t.Fatal("failed stat returned misleading status")
	}
}
