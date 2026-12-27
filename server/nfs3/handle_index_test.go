package nfs3

import (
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

func TestCommitSurvivingSibling(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	dir, e := filepath.EvalSymlinks(t.TempDir())
	must(e)
	must(os.Chmod(dir, 0700))
	s, e := drive.Open(filepath.Join(dir, "data"), 8<<20)
	must(e)
	defer s.Close()
	var reject atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reject.Load() && r.URL.Path == "/v1/stable" {
			w.WriteHeader(503)
			return
		}
		s.ServeHTTP(w, r)
	}))
	defer api.Close()
	c, e := bridge.New(api.URL, "local", "synthetic")
	must(e)
	defer c.Close()
	must(c.Open(ctx, filepath.Join(dir, "journal"), false))
	must(c.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/a", Data: []byte("abc")}))
	must(c.Apply(ctx, 1, drive.Operation{Kind: "link", Path: "/a", To: "/unknown"}))
	b, root, e := NewDriveBackend(ctx, c)
	must(e)
	call := func(r Request, want uint32) Result {
		t.Helper()
		got, code := b.Do(ctx, r)
		if code != want {
			t.Fatalf("proc %d got %d want %d", r.Proc, code, want)
		}
		return got
	}
	old := call(Request{Proc: 3, Handle: root, Name: "a"}, 0)
	call(Request{Proc: 12, Handle: root, Name: "a"}, 0)
	replacement := call(Request{Proc: 8, Handle: root, Name: "a", Unchecked: true}, 0)
	if replacement.Entry.Inode == old.Entry.Inode {
		t.Fatal("inode reuse")
	}
	reject.Store(true)
	if call(Request{Proc: 21, Handle: old.Handle}, 5).Synced {
		t.Fatal("acknowledged failed barrier")
	}
	call(Request{Proc: 12, Handle: root, Name: "a"}, 5)
	reject.Store(false)
	committed := call(Request{Proc: 21, Handle: old.Handle}, 0)
	if !committed.Synced || committed.Entry.Inode != old.Entry.Inode || committed.Entry.Path != "/unknown" {
		t.Fatal("wrong commit scope")
	}
	if data := call(Request{Proc: 6, Handle: old.Handle, Count: 4}, 0); string(data.Data) != "abc" || !data.EOF {
		t.Fatal(data)
	}
	call(Request{Proc: 14, Handle: root, Name: "a", Other: root, NewName: "unknown"}, 0)
	if call(Request{Proc: 21, Handle: old.Handle}, 70).Synced {
		t.Fatal("synced stale handle")
	}
	if !call(Request{Proc: 21, Handle: replacement.Handle}, 0).Synced {
		t.Fatal("lost renamed handle")
	}

	call(Request{Proc: 12, Handle: root, Name: "unknown"}, 0)
	call(Request{Proc: 21, Handle: replacement.Handle}, 70)
	call(Request{Proc: 21, Handle: make([]byte, 31)}, 70)
	want := CommitCounters{AfterOverwrite: 1, AfterRemove: 1, Rediscovered: 1, BarrierFailed: 1, UnknownHandle: 1}
	if stats := b.CommitStats(); stats != want {
		t.Fatal(stats)
	}
	sub := call(Request{Proc: 9, Handle: root, Name: "sub"}, 0)
	child := call(Request{Proc: 8, Handle: sub.Handle, Name: "child", Unchecked: true}, 0)
	call(Request{Proc: 15, Handle: child.Handle, Other: root, Name: "linked"}, 0)
	call(Request{Proc: 14, Handle: root, Name: "sub", Other: root, NewName: "moved"}, 0)
	call(Request{Proc: 12, Handle: root, Name: "linked"}, 0)
	if got := call(Request{Proc: 21, Handle: child.Handle}, 0); !got.Synced || got.Entry.Path != "/moved/child" {
		t.Fatal(got)
	}
	if b.CommitStats() != want {
		t.Fatal("unnecessary recovery")
	}
	for p, id := range b.paths {
		if _, ok := b.aliases[id][p]; !ok {
			t.Fatal("missing reverse mapping")
		}
	}
	for id, set := range b.aliases {
		for p := range set {
			if b.paths[p] != id {
				t.Fatal("missing forward mapping")
			}
		}
	}
}

// Files that came and went must not use up the session.
func TestHandlesSurviveChurn(t *testing.T) {
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0700)
	s, err := drive.Open(filepath.Join(dir, "data"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	api := httptest.NewServer(s)
	defer api.Close()
	c, err := bridge.New(api.URL, "local", "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err = c.Open(ctx, filepath.Join(dir, "journal"), false); err != nil {
		t.Fatal(err)
	}
	b, root, err := NewDriveBackend(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	b.maxHandles = 6
	kept, code := b.Do(ctx, Request{Proc: 8, Handle: root, Name: "kept"})
	if code != 0 {
		t.Fatal(code)
	}
	for i := range 20 {
		gone, code := b.Do(ctx, Request{Proc: 8, Handle: root, Name: "tmp"})
		if code != 0 || len(gone.Handle) != 32 {
			t.Fatal(i, code)
		}
		if _, code = b.Do(ctx, Request{Proc: 12, Handle: root, Name: "tmp"}); code != 0 {
			t.Fatal(i, code)
		}
		if _, code = b.Do(ctx, Request{Proc: 1, Handle: gone.Handle}); code != 70 {
			t.Fatal(i, code)
		}
	}
	if got, code := b.Do(ctx, Request{Proc: 1, Handle: kept.Handle}); code != 0 || got.Entry.Path != "/kept" || len(b.handles) > 6 || len(b.keys) != len(b.handles) {
		t.Fatal(code, got.Entry, len(b.handles), len(b.keys))
	}
}
