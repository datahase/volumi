package nfs3

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

func TestHeldNamesNested(t *testing.T) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(err)
	must(os.Chmod(dir, 0700))
	store, err := drive.CreateJournal(filepath.Join(dir, "store"), 8<<20)
	must(err)
	defer store.Close()
	var lookups atomic.Int64
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Get("X-Volumi-Hold")) != 64 {
			t.Error("missing hold")
			w.WriteHeader(403)
			return
		}
		switch r.URL.Path {
		case "/v1/hold":
			fmt.Fprint(w, `{"held":true,"revision":0}`)
			return
		case "/v1/release":
			fmt.Fprint(w, `{"released":true}`)
			return
		case "/v1/lookup", "/v1/inspect", "/v1/stat":
			lookups.Add(1)
		}
		store.ServeHTTP(w, r)
	}))
	defer api.Close()
	c, err := bridge.New(api.URL, "fixture", "device")
	must(err)
	defer c.Close()
	must(c.Open(ctx, filepath.Join(dir, "journal"), false))
	_, err = c.AcquireHold(ctx)
	must(err)
	// This pre-existing directory was never enumerated. In particular,
	// changing its mode must not create an empty membership set.
	must(c.Apply(ctx, 0, drive.Operation{Kind: "mkdir", Path: "/existing"}))
	must(c.Apply(ctx, 1, drive.Operation{Kind: "create", Path: "/existing/value"}))
	b, root, err := NewDriveBackend(ctx, c)
	must(err)
	call := func(r Request, code uint32, expected int64) Result {
		t.Helper()
		before := lookups.Load()
		result, got := b.Do(ctx, r)
		if n := lookups.Load() - before; got != code || expected >= 0 && n != expected {
			t.Fatalf("proc %d %q got status=%d inspections=%d want %d/%d", r.Proc, r.Name, got, n, code, expected)
		}
		return result
	}
	lookup := func(dir []byte, name string, code uint32, inspections int64) Result {
		t.Helper()
		return call(Request{Proc: 3, Handle: dir, Name: name}, code, inspections)
	}
	old := lookup(root, "existing", 0, 0)
	mode := uint32(0700)
	call(Request{Proc: 2, Handle: old.Handle, Mode: &mode}, 0, 0)
	lookup(old.Handle, "value", 0, 1)
	deps := call(Request{Proc: 9, Handle: root, Name: "node_modules"}, 0, 0)
	pkg := call(Request{Proc: 9, Handle: deps.Handle, Name: "pkg"}, 0, 0)
	lookup(pkg.Handle, "missing", 2, 0)
	f := call(Request{Proc: 8, Handle: pkg.Handle, Name: "index.js"}, 0, 0)
	call(Request{Proc: 7, Handle: f.Handle, Count: 1, Data: []byte("x")}, 0, 0)
	lookup(root, "other", 2, 0)
	lookup(deps.Handle, "other", 2, 0)
	lookup(pkg.Handle, "other", 2, 0)
	// Forget the positive attribute only. Membership may prove absence
	// but it never supplies a file identity or authorizes an existing file.
	item := b.view.entries["/node_modules/pkg/index.js"]
	if item == nil {
		t.Fatal("missing positive")
	}
	b.view.retained -= item.Value.(*sessionRecord).charge
	b.view.lru.Remove(item)
	delete(b.view.entries, "/node_modules/pkg/index.js")
	if got := lookup(pkg.Handle, "index.js", 0, 1); got.Entry.Inode != f.Entry.Inode || got.Entry.Size != 1 {
		t.Fatal("reloaded wrong inode or size")
	}
	call(Request{Proc: 14, Handle: pkg.Handle, Name: "index.js", Other: root, NewName: "main.js"}, 0, -1)
	if len(b.view.names.dirs) != 0 {
		t.Fatal("rename kept complete membership")
	}
	lookup(pkg.Handle, "index.js", 2, 1)
	if got := lookup(root, "main.js", 0, -1); got.Entry.Inode != f.Entry.Inode {
		t.Fatal("rename lost inode")
	}
	must(c.ReleaseHold(ctx))
}

func TestHeldNamesBoundsAndFences(t *testing.T) {
	var v heldView
	if !v.begin(1, 1) {
		t.Fatal("begin")
	}
	v.names.revision = 1
	root := drive.Entry{Path: "/", Inode: 2, Kind: "dir", Mode: 0755, Version: 1, Links: 2}
	v.names.seed(root)
	for i := 0; i < heldDirectoryLimit+8; i++ {
		d := root
		d.Path = fmt.Sprintf("/pkg%d", i)
		d.Inode = uint64(i + 3)
		v.names.include(d.Path)
		v.names.seed(d)
		if !v.names.absent(1, d, "other") {
			t.Fatal("fresh mkdir not known empty")
		}
		for j := 0; j < 32; j++ {
			name := fmt.Sprintf("%03d", j) + strings.Repeat("x", 251)
			v.names.include(d.Path + "/" + name)
			if v.names.absent(1, d, name) {
				t.Fatal("false negative")
			}
		}
		if len(v.names.dirs) > heldDirectoryLimit || v.names.bytes > heldNameLimit {
			t.Fatal("membership unbounded")
		}
	}
	if v.names.dirs["/pkg0"] != nil || v.names.dirs["/"] == nil {
		t.Fatal("retained oldest or lost root")
	}
	wrong := root
	wrong.Inode++
	if v.names.absent(1, wrong, "missing") || v.names.absent(2, root, "missing") {
		t.Fatal("accepted unrelated identity")
	}
	wrong = root
	wrong.Mode = 0600
	if _, _, known := v.child(wrong, "missing"); known {
		t.Fatal("negative without search permission")
	}
	prior := v.snapshotNames()
	v.reset()
	if !v.begin(2, 3) {
		t.Fatal("begin after skip")
	}
	v.restoreNames(prior)
	if v.names.absent(3, root, "missing") {
		t.Fatal("stale membership survived skipped revision")
	}
	v.names.seed(root)
	for i := 0; i <= sessionCacheEntries; i++ {
		v.names.include(fmt.Sprintf("/%d", i))
	}
	if v.names.dirs["/"] != nil || v.names.bytes != 0 || v.names.absent(3, root, "0") {
		t.Fatal("partial oversized set")
	}
	v.names.seed(root)
	for i := 0; i < heldDirectoryLimit; i++ {
		d := root
		d.Path = fmt.Sprintf("/empty%d", i)
		d.Inode = uint64(i + 3)
		v.names.seed(d)
	}
	if len(v.names.dirs) != heldDirectoryLimit || v.names.dirs["/"] == nil || v.names.dirs["/empty0"] != nil || v.names.dirs["/empty1"] == nil {
		t.Fatal("directory cap")
	}
	v.reset()
	if _, _, known := v.child(root, "missing"); known || v.names.bytes != 0 {
		t.Fatal("cache used after reset")
	}
}
