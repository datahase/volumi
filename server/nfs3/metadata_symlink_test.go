package nfs3

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

func TestRelativeNPMReadlink(t *testing.T) {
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
	api := httptest.NewServer(store)
	defer api.Close()
	c, err := bridge.New(api.URL, "synthetic", "test")
	must(err)
	must(c.Open(ctx, filepath.Join(dir, "journal"), false))
	defer c.Close()
	b, root, err := NewDriveBackend(ctx, c)
	must(err)
	do := func(q Request, want uint32) Result {
		t.Helper()
		res, status := b.Do(ctx, q)
		if status != want {
			t.Fatalf("proc %d status %d want %d", q.Proc, status, want)
		}
		return res
	}
	modules := do(Request{Proc: 9, Handle: root, Name: "node_modules"}, 0).Handle
	bin := do(Request{Proc: 9, Handle: modules, Name: ".bin"}, 0).Handle
	target := "../next/dist/bin/next"
	h := do(Request{Proc: 10, Handle: bin, Name: "next", Target: target}, 0).Handle
	read := Request{Proc: 5, Handle: h}
	if string(do(read, 0).Data) != target {
		t.Fatal("target")
	}
	do(Request{Proc: 10, Handle: bin, Name: "bad", Target: "../../../escape"}, 22)
	do(Request{Proc: 10, Handle: bin, Name: "bad", Target: "../next/../escape"}, 22)
	other := do(Request{Proc: 10, Handle: bin, Name: "other", Target: target}, 0).Handle
	do(Request{Proc: 14, Handle: bin, Name: "other", Other: modules, NewName: "other"}, 0)
	do(Request{Proc: 5, Handle: other}, 13)
	do(read, 0)
	// The target would still be legal one level up, but the old directory
	// handle may have cached aliases. Deny upward traversal until remount.
	do(Request{Proc: 14, Handle: modules, Name: ".bin", Other: root, NewName: "bin"}, 0)
	do(read, 13)
	do(Request{Proc: 10, Handle: bin, Name: "bad", Target: "../x"}, 22)
	b, root, err = NewDriveBackend(ctx, c)
	must(err)
	bin = do(Request{Proc: 3, Handle: root, Name: "bin"}, 0).Handle
	h = do(Request{Proc: 3, Handle: bin, Name: "next"}, 0).Handle
	if string(do(Request{Proc: 5, Handle: h}, 0).Data) != target {
		t.Fatal("fresh session")
	}
}
