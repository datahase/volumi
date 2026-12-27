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

func TestMetadataRoundTrips(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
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
	var calls, pinned atomic.Int64
	var reject atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if reject.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path == "/v1/stat" && r.URL.Query().Has("revision") {
			pinned.Add(1)
		}
		store.ServeHTTP(w, r)
	}))
	defer api.Close()
	c, err := bridge.New(api.URL, "synthetic", "test")
	must(err)
	must(c.Open(ctx, filepath.Join(dir, "journal"), false))
	defer c.Close()
	b, root, err := NewDriveBackend(ctx, c)
	must(err)
	call := func(req Request, want uint32) Result {
		t.Helper()
		got, status := b.Do(ctx, req)
		if status != want {
			t.Fatalf("proc %d got %d, want %d", req.Proc, status, want)
		}
		return got
	}
	mode := uint32(0600)
	h := call(Request{Handle: root, Proc: 8, Name: "file", Unchecked: true, Mode: &mode}, 0).Handle
	if pinned.Load() != 1 {
		t.Fatal("create post-stat must be pinned")
	}
	calls.Store(0)
	for i := 0; i < 32; i++ {
		e := call(Request{Proc: 1, Handle: h}, 0).Entry
		if e.Mode != 0600 || e.Path != "/file" {
			t.Fatal(e)
		}
	}
	if n := calls.Load(); n != 32 {
		t.Fatalf("32 GETATTR: %d HTTP requests", n)
	}
	t.Logf("32 GETATTR: %d HTTP requests", calls.Load())
	write := Request{Handle: h, Proc: 7, Data: []byte("abc"), Count: 3}
	calls.Store(0)
	for i := 0; i < 8; i++ {
		write.Offset = uint64(i * 3)
		call(write, 0)
	}
	if n := calls.Load(); n != 24 || pinned.Load() != 9 {
		t.Fatalf("8 writes: %d HTTP requests, %d conditional metadata requests including create", n, pinned.Load())
	}
	t.Logf("8 UNSTABLE writes: %d HTTP requests", calls.Load())
	rev := store.Status().Revision
	reject.Store(true)
	call(write, 13)
	call(Request{Proc: 1, Handle: h}, 13)
	reject.Store(false)
	if store.Status().Revision != rev {
		t.Fatal("authorization bypass")
	}
	// An out-of-band operation bypasses the backend's cached post-attributes.
	must(c.Apply(ctx, rev, drive.Operation{Kind: "chmod", Path: "/file", Mode: 0400}))
	call(write, 13)
	if store.Status().Revision != rev+1 {
		t.Fatal("used stale writable mode")
	}
	must(c.Apply(ctx, rev+1, drive.Operation{Kind: "rename", Path: "/file", To: "/other"}))
	must(c.Apply(ctx, rev+2, drive.Operation{Kind: "create", Path: "/file", Mode: 0600}))
	call(write, 70)
	if store.Status().Revision != rev+3 {
		t.Fatal("write to replacement inode")
	}
}
