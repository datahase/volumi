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

// Exercise the actual client, backend, and store over private loopback.
// Only the backend mode is selected directly. No host mounts.
func TestFSSTATInspection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := drive.Open(filepath.Join(dir, "store"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var calls, inspects atomic.Uint64
	var unsupported atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer ephemeral" || r.Header.Get("X-Volumi-Workspace") != "test" {
			w.WriteHeader(401)
			return
		}
		if r.URL.Path == "/v1/inspect" {
			if r.URL.Query().Get("capacity") != "1" {
				t.Error("missing capacity selector")
			}
			inspects.Add(1)
			if unsupported.Load() {
				w.WriteHeader(404)
				return
			}
		}
		s.ServeHTTP(w, r)
	}))
	defer api.Close()
	c, err := bridge.New(api.URL, "test", "ephemeral")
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
	call := func(handle []byte, status uint32, want uint64) Result {
		t.Helper()
		n := calls.Load()
		out, got := b.Do(ctx, Request{Proc: 18, Handle: handle})
		if got != status || calls.Load()-n != want {
			t.Fatalf("status %d calls %d", got, calls.Load()-n)
		}
		if got == 0 && out.Capacity != s.Status() {
			t.Fatal("capacity mismatch", out.Capacity, s.Status())
		}
		return out
	}
	call(root, 0, 2)
	if inspects.Load() != 0 {
		t.Fatal("ordinary backend used extension")
	}
	b.inspect = true
	for i := 0; i < 120; i++ {
		if out := call(root, 0, 1); out.Entry.Inode != 2 || out.Capacity.Revision != 0 {
			t.Fatal("wrong root")
		}
	}
	if inspects.Load() != 120 {
		t.Fatal("inspection count")
	}
	unsupported.Store(true)
	call(root, 5, 1)
	unsupported.Store(false)
	call(root, 0, 1)
	if err = c.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/a", Data: []byte("payload")}); err != nil {
		t.Fatal(err)
	}
	f, code := b.Do(ctx, Request{Proc: 3, Handle: root, Name: "a"})
	if code != 0 {
		t.Fatal(code)
	}
	if out := call(f.Handle, 0, 1); out.Capacity.Revision != 1 || out.Entry.Size != 7 {
		t.Fatal("stale snapshot")
	}
	if err = c.Apply(ctx, 1, drive.Operation{Kind: "rename", Path: "/a", To: "/b"}); err != nil {
		t.Fatal(err)
	}
	call(f.Handle, 70, 1)
	call(f.Handle, 70, 0)
	if out := call(root, 0, 1); out.Capacity.Revision != 2 {
		t.Fatal("stale quota")
	}
}
