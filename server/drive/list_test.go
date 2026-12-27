package drive

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestListOmitsHardLinkAttributesButStatRetainsThem(t *testing.T) {
	s := fixture(t)
	attr := bytes.Repeat([]byte{1, 2, 3, 4}, 16384)
	check[Receipt](t, s, mutations, mutation("seed", 0,
		Operation{Kind: "create", Path: "/one", Mode: 0600},
		Operation{Kind: "link", Path: "/one", To: "/two"},
		Operation{Kind: "setxattr", Path: "/one", Key: "user.attr", Data: attr}))
	w := request(s, "/v1/list?path=/", nil)
	if w.Code != 200 || bytes.Contains(w.Body.Bytes(), []byte(`"xattrs"`)) || w.Body.Len() > 1024 {
		t.Fatalf("unexpected directory payload: HTTP %d, %d bytes", w.Code, w.Body.Len())
	}
	var list List
	if json.Unmarshal(w.Body.Bytes(), &list) != nil || list.Revision != 1 || len(list.Entries) != 2 ||
		list.Entries[0].Path != "/one" || list.Entries[1].Path != "/two" || list.Entries[0].Inode != list.Entries[1].Inode {
		t.Fatal("lost hard link metadata")
	}
	for _, e := range list.Entries {
		detailed := check[Entry](t, s, "/v1/stat?path="+e.Path+"&revision=1", nil)
		if !bytes.Equal(detailed.Xattrs["user.attr"], attr) {
			t.Fatal("stat lost xattrs")
		}
	}
}

func TestListCapsEscapedBytesBeforeWritingHeaders(t *testing.T) {
	s := fixture(t)
	check[Receipt](t, s, mutations, mutation("seed", 0, Operation{Kind: "create", Path: "/one", Mode: 0600}))
	// Populate only the in-memory read fixture. JSON escapes each '<' as six bytes.
	id := s.state.Live.Paths["/one"]
	for i := 0; i < 6000; i++ {
		s.state.Live.Paths[fmt.Sprintf("/%04d%s", i, strings.Repeat("<", 244))] = id
	}
	w := request(s, "/v1/list?path=/", nil)
	if w.Code != http.StatusRequestEntityTooLarge || w.Body.String() != "{\"error\":\"EFBIG\"}\n" {
		t.Fatalf("expected standalone EFBIG response, got %d and %d bytes", w.Code, w.Body.Len())
	}
	if stat(t, s, "/one").Inode != id {
		t.Fatal("oversized listing altered metadata")
	}
}

func TestListPagesAndNames(t *testing.T) {
	s := fixture(t)
	var ops []Operation
	for _, name := range []string{"/d", "/d0"} {
		ops = append(ops, Operation{Kind: "mkdir", Path: name, Mode: 0700})
	}
	for _, name := range []string{"/d/a", "/d/b c", "/d/é", "/d/._a", "/d/z", "/d0/x"} {
		ops = append(ops, Operation{Kind: "create", Path: name, Mode: 0600})
	}
	check[Receipt](t, s, mutations, mutation("seed", 0, ops...))
	list := func(q string) (out []string) {
		for _, e := range check[List](t, s, "/v1/list?path=/d&revision=1&"+q, nil).Entries {
			out = append(out, e.Path)
		}
		return
	}
	var all []string
	for after := ""; ; {
		page := list("limit=2&after=" + url.QueryEscape(after))
		all = append(all, page...)
		if len(page) < 2 {
			break
		}
		after = path.Base(page[1])
	}
	if want := list(""); len(want) != 5 || !slices.Equal(all, want) {
		t.Fatal(all, want)
	}
	if got := list("names=" + url.QueryEscape("z/gone/._a/z/b c")); !slices.Equal(got, []string{"/d/._a", "/d/b c", "/d/z"}) {
		t.Fatal(got)
	}
	for _, bad := range []string{"limit=0", "limit=1025", "after=a", "names=", "names=..", "names=a//b", "names=a&limit=1", "names=a" + strings.Repeat("/a", MaxListNames)} {
		if w := request(s, "/v1/list?path=/d&"+bad, nil); w.Code != http.StatusBadRequest {
			t.Fatal(bad, w.Code)
		}
	}
}

// 100,000 names in batches, as the working set sends them, then a reopen.
func TestManyNames(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 100,000 files")
	}
	root := filepath.Join(t.TempDir(), "store")
	s, err := CreateJournal(root, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	const dirs, each = 160, 625
	rev, start := uint64(0), time.Now()
	var last time.Duration
	var ops []Operation
	send := func() {
		if len(ops) == 0 {
			return
		}
		at := time.Now()
		if w := request(s, "/v1/mutations", mutation(fmt.Sprint("m", rev), rev, ops...)); w.Code != 200 {
			t.Fatal(rev, w.Code, w.Body.String())
		}
		ops, last = nil, time.Since(at)
		rev++
	}
	for d := range dirs {
		ops = append(ops, Operation{Kind: "mkdir", Path: fmt.Sprintf("/d%d", d), Mode: 0700})
		for f := range each {
			ops = append(ops, Operation{Kind: "create", Path: fmt.Sprintf("/d%d/file-%d", d, f), Mode: 0600, Data: []byte("same")})
			if len(ops) == 64 {
				send()
			}
		}
	}
	send()
	total := time.Since(start)
	at := time.Now()
	ops = []Operation{{Kind: "rename", Path: "/d7", To: "/moved"}, {Kind: "link", Path: "/d8/file-1", To: "/d8/link"}}
	send()
	rename := time.Since(at)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	at = time.Now()
	if s, err = OpenExisting(root, 1<<30); err != nil {
		t.Fatal(err)
	}
	reopened := time.Since(at)
	if len(s.state.Live.Paths) != dirs*(each+1)+2 || s.state.Live.Nodes[s.state.Live.Paths["/d8/link"]].Links != 2 {
		t.Fatal(len(s.state.Live.Paths))
	}
	at = time.Now()
	if got := check[List](t, s, "/v1/list?path=/moved&limit=1024", nil); len(got.Entries) != each {
		t.Fatal(len(got.Entries))
	}
	t.Logf("%d names, %d transactions in %v, last %v, rename %v, reopen %v, list %v", len(s.state.Live.Paths), rev, total, last, rename, reopened, time.Since(at))
}
