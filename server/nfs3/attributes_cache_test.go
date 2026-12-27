package nfs3

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

func TestPostAttributesOwnershipAndScope(t *testing.T) {
	h := bytes.Repeat([]byte{3}, 32)
	b := DriveBackend{handles: map[string]uint64{string(h): 3}, paths: map[string]uint64{"/a": 3}, aliases: map[uint64]map[string]struct{}{3: {"/a": {}}}}
	atime := int64(88)
	entry := drive.Entry{Path: "/a", Kind: "file", Inode: 3, AccessedNs: &atime, CreateVerifier: []byte("12345678"), Xattrs: map[string][]byte{"k": {42}}}
	b.cacheAttributes(entry, 5)
	poison := func(e drive.Entry) {
		*e.AccessedNs = 99
		e.CreateVerifier[0] = 0
		e.Xattrs["k"][0] = 0
		delete(e.Xattrs, "k")
	}
	poison(entry)
	for _, proc := range []uint32{2, 7, 21} {
		got, ok := b.cachedAttributes(Request{Proc: proc, Handle: h}, 5)
		if !ok || *got.AccessedNs != 88 || string(got.CreateVerifier) != "12345678" || !bytes.Equal(got.Xattrs["k"], []byte{42}) {
			t.Fatal(proc, got)
		}
		poison(got)
	}
	r := Request{Proc: 21, Handle: h}
	miss := func(r Request, rev uint64) {
		t.Helper()
		if _, ok := b.cachedAttributes(r, rev); ok {
			t.Fatal("invalid reuse", r.Proc, rev)
		}
	}
	miss(r, 6)
	miss(Request{Proc: 1, Handle: h}, 5)
	miss(Request{Proc: 2, Handle: make([]byte, 32)}, 5)
	delete(b.aliases[3], "/a")
	miss(r, 5)
	b.aliases[3]["/a"] = struct{}{}
	b.paths["/a"] = 4
	miss(r, 5)
	b.paths["/a"] = 3
	entry.Xattrs["k"] = make([]byte, 64<<10)
	b.cacheAttributes(entry, 5)
	miss(r, 5)
}

func TestAttributeHitStillRequiresRevisionAndBarrier(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(err)
	must(os.Chmod(dir, 0700))
	store, err := drive.Open(filepath.Join(dir, "store"), 8<<20)
	must(err)
	defer store.Close()
	var stats, posts, status, barriers atomic.Int32
	var deny, fail atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/status":
			status.Add(1)
			if deny.Load() {
				w.WriteHeader(403)
				return
			}
		case "/v1/stat":
			if r.URL.Query().Has("revision") {
				posts.Add(1)
			} else {
				stats.Add(1)
			}
		case "/v1/stable":
			barriers.Add(1)
			if fail.Load() {
				w.WriteHeader(503)
				return
			}
		}
		store.ServeHTTP(w, r)
	}))
	defer api.Close()
	client, err := bridge.New(api.URL, "test", "synthetic")
	must(err)
	defer client.Close()
	must(client.Open(ctx, filepath.Join(dir, "journal"), false))
	b, root, err := NewDriveBackend(ctx, client)
	must(err)
	call := func(r Request, want uint32) Result {
		t.Helper()
		got, code := b.Do(ctx, r)
		if code != want {
			t.Fatalf("proc %d got %d want %d", r.Proc, code, want)
		}
		return got
	}
	f := call(Request{Proc: 8, Handle: root, Name: "a", Exclusive: []byte("12345678")}, 0)
	stats.Store(0)
	status.Store(0)
	posts.Store(0)
	mode := uint32(0400)
	atime := int64(42)
	call(Request{Proc: 2, Handle: f.Handle, Mode: &mode, Atime: &atime}, 0)
	write := Request{Proc: 7, Handle: f.Handle, Count: 1, Data: []byte("a")}
	call(write, 0)
	call(write, 13)
	commit := Request{Proc: 21, Handle: f.Handle}
	got := call(commit, 0)
	if !got.Synced || got.Entry.Mode != 0400 || got.Entry.Size != 1 || got.Entry.AccessedNs == nil || *got.Entry.AccessedNs != 42 {
		t.Fatal(got)
	}
	if stats.Load() != 0 || posts.Load() != 2 || status.Load() != 4 || barriers.Load() != 1 {
		t.Fatal("stat, post-stat, revision, barrier", stats.Load(), posts.Load(), status.Load(), barriers.Load())
	}
	deny.Store(true)
	call(commit, 13)
	deny.Store(false)
	fail.Store(true)
	if call(commit, 5).Synced {
		t.Fatal("masked barrier failure")
	}
	if barriers.Load() != 2 {
		t.Fatal("missing failed barrier")
	}
	fail.Store(false)
	if !call(commit, 0).Synced || barriers.Load() != 3 {
		t.Fatal("missing recovery barrier")
	}
	must(client.Apply(ctx, 3, drive.Operation{Kind: "chmod", Path: "/a", Mode: 0600}))
	if got := call(commit, 0); got.Entry.Mode != 0600 || stats.Load() != 1 || barriers.Load() != 4 {
		t.Fatal("stale attributes reused", got)
	}
}
