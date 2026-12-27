package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"volumi.local/server/drive"
)

// restartable is one real store behind a loopback listener that can vanish
// mid-request and return on the same or another port.
type restartable struct {
	t     *testing.T
	path  string
	peer  *holdPeer
	http  *http.Server
	l     net.Listener
	addr  string
	drop  atomic.Int32 // commit this many stable POSTs, then lose the reply
	posts atomic.Int32
}

func newRestartable(t *testing.T) *restartable {
	r := &restartable{t: t, path: filepath.Join(t.TempDir(), "store"), addr: "127.0.0.1:0"}
	store, err := drive.CreateJournal(r.path, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	r.peer = &holdPeer{store: store}
	r.start()
	t.Cleanup(func() { r.http.Close(); r.peer.store.Close() })
	return r
}
func (r *restartable) url() string { return "http://" + r.addr }
func (r *restartable) start() {
	r.t.Helper()
	l, err := net.Listen("tcp4", r.addr)
	// Restarts need the same port back. Stay below the ephemeral range, or a
	// parallel test's outgoing connection may take it in between.
	for i := 0; r.http == nil && (i == 0 || err != nil) && i < 50; i++ {
		if l != nil {
			l.Close()
		}
		l, err = net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", 20000+rand.IntN(12000)))
	}
	if err != nil {
		r.t.Fatal(err)
	}
	r.addr = l.Addr().String()
	r.http = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/v1/stable-mutations" && q.Method == "POST" {
			r.posts.Add(1)
			if r.drop.Add(-1) >= 0 {
				r.peer.ServeHTTP(discard{http.Header{}}, q)
				panic(http.ErrAbortHandler)
			}
		}
		r.peer.ServeHTTP(w, q)
	})}
	r.l = l
	go r.http.Serve(l)
}

type discard struct{ h http.Header }

func (d discard) Header() http.Header         { return d.h }
func (d discard) Write(b []byte) (int, error) { return len(b), nil }
func (d discard) WriteHeader(int)             {}

// stop closes connections without a drain and reopens the store from disk.
func (r *restartable) stop() {
	r.t.Helper()
	r.http.Close()
	r.l.Close() // Serve may not have registered it yet
	r.peer.mu.Lock()
	defer r.peer.mu.Unlock()
	if err := r.peer.store.Close(); err != nil {
		r.t.Fatal(err)
	}
	var err error
	if r.peer.store, err = drive.OpenExisting(r.path, 64<<20); err != nil {
		r.t.Fatal(err)
	}
}

func waitState(t *testing.T, w *WorkingSet, want string) LocalStatus {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if s := w.Status(); s.State() == want {
			return s
		}
	}
	t.Fatalf("state %s, want %s: %+v", w.Status().State(), want, w.Status())
	return LocalStatus{}
}

// tree renders names, kinds, modes, targets and bytes, but no identities.
func localTree(t *testing.T, ctx context.Context, w *WorkingSet) map[string]string {
	t.Helper()
	out := map[string]string{}
	for dirs := []string{"/"}; len(dirs) > 0; dirs = dirs[1:] {
		for _, e := range w.List(dirs[0]) {
			var data []byte
			if e.Kind == "dir" {
				dirs = append(dirs, e.Path)
			} else if e.Kind == "file" {
				if err := w.Fetch(ctx, e.Path); err != nil {
					t.Fatal(e.Path, err)
				}
				data, _, _, _ = w.Local(e.Path)
			}
			out[e.Path] = fmt.Sprintf("%s %o %q %x", e.Kind, e.Mode, e.Target, data)
		}
	}
	return out
}
func remoteTree(t *testing.T, ctx context.Context, url string) map[string]string {
	t.Helper()
	c, err := New(url, "synthetic", holdFixtureToken)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	out := map[string]string{}
	for dirs := []string{"/"}; len(dirs) > 0; dirs = dirs[1:] {
		list, err := c.List(ctx, dirs[0])
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range list {
			var data []byte
			if e.Kind == "dir" {
				dirs = append(dirs, e.Path)
			} else if e.Kind == "file" {
				if data, err = c.readRemote(ctx, e, 0, int(e.Size)); err != nil {
					t.Fatal(e.Path, err)
				}
			}
			out[e.Path] = fmt.Sprintf("%s %o %q %x", e.Kind, e.Mode, e.Target, data)
		}
	}
	return out
}
func sameTree(t *testing.T, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("names %d want %d\n%v\n%v", len(got), len(want), got, want)
	}
	for p, v := range want {
		if got[p] != v {
			t.Fatalf("%s\n got %s\nwant %s", p, got[p], v)
		}
	}
}

func must(t *testing.T, r MacReceipt, err error) uint64 {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return r.Generation
}
func ptr[T any](v T) *T { return &v }

// developerEdits covers an editor save, a read-only object, a moved package
// directory with its relative launcher, truncation and removal.
func developerEdits(t *testing.T, w *WorkingSet) uint64 {
	t.Helper()
	save := func(e LocalEdit) uint64 { t.Helper(); r, err := w.Save(e); return must(t, r, err) }
	change := func(op drive.Operation) uint64 { t.Helper(); r, err := w.Change(op); return must(t, r, err) }
	change(drive.Operation{Kind: "mkdir", Path: "/src", Mode: 0755})
	change(drive.Operation{Kind: "mkdir", Path: "/src/lib", Mode: 0755})
	save(LocalEdit{Path: "/src/lib/run.js", Create: true, Mode: ptr(uint32(0755)), Data: []byte("#!/bin/sh\necho one\n")})
	save(LocalEdit{Path: "/src/app.js", Create: true, Data: []byte("first")})
	save(LocalEdit{Path: "/src/.app.js.tmp", Create: true, Data: []byte("second\x00")})
	change(drive.Operation{Kind: "rename", Path: "/src/.app.js.tmp", To: "/src/app.js"})
	save(LocalEdit{Path: "/src/object", Create: true, Mode: ptr(uint32(0444)), Data: []byte{0, 255}})
	save(LocalEdit{Path: "/src/object", Offset: 2, Data: []byte{7}})
	change(drive.Operation{Kind: "symlink", Path: "/src/run", Target: "lib/run.js"})
	change(drive.Operation{Kind: "rename", Path: "/src", To: "/pkg"})
	save(LocalEdit{Path: "/pkg/lib/run.js", Truncate: ptr(10)})
	save(LocalEdit{Path: "/gone", Create: true})
	change(drive.Operation{Kind: "unlink", Path: "/gone"})
	change(drive.Operation{Kind: "mkdir", Path: "/empty", Mode: 0700})
	return change(drive.Operation{Kind: "rmdir", Path: "/empty"})
}

var developerTree = map[string]string{
	"/pkg":            `dir 755 "" `,
	"/pkg/lib":        `dir 755 "" `,
	"/pkg/lib/run.js": fmt.Sprintf("file 755 %q %x", "", "#!/bin/sh\n"),
	"/pkg/app.js":     fmt.Sprintf("file 600 %q %x", "", "second\x00"),
	"/pkg/object":     fmt.Sprintf("file 444 %q %x", "", []byte{0, 255, 7}),
	"/pkg/run":        `symlink 777 "lib/run.js" `,
}

func TestWorksetNamespace(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srv, dir := newRestartable(t), privatePath(t)
	w := openSet(t, ctx, srv.url(), dir)
	last := developerEdits(t, w)
	before, _ := w.Stat("/pkg/app.js")
	for _, c := range []struct {
		op   drive.Operation
		want error
	}{
		{drive.Operation{Kind: "rmdir", Path: "/pkg"}, syscall.ENOTEMPTY},
		{drive.Operation{Kind: "unlink", Path: "/pkg"}, syscall.EISDIR},
		{drive.Operation{Kind: "rename", Path: "/pkg", To: "/pkg/lib/x"}, os.ErrInvalid},
		{drive.Operation{Kind: "rename", Path: "/pkg/app.js", To: "/pkg/lib"}, syscall.EISDIR},
		{drive.Operation{Kind: "rename", Path: "/none", To: "/x"}, os.ErrNotExist},
		{drive.Operation{Kind: "mkdir", Path: "/pkg", Mode: 0755}, os.ErrExist},
		{drive.Operation{Kind: "mkdir", Path: "/locked", Mode: 0500}, syscall.EACCES},
		{drive.Operation{Kind: "symlink", Path: "/out", Target: "../etc/passwd"}, os.ErrInvalid},
		{drive.Operation{Kind: "symlink", Path: "/out", Target: "/etc/passwd"}, os.ErrInvalid},
		{drive.Operation{Kind: "mkdir", Path: "/pkg/app.js/x", Mode: 0755}, syscall.ENOTDIR},
	} {
		if _, err := w.Change(c.op); !errors.Is(err, c.want) {
			t.Fatalf("%+v: %v", c.op, err)
		}
	}
	if w.Status().Local != last {
		t.Fatal("a refused change consumed a generation")
	}
	sameTree(t, localTree(t, ctx, w), developerTree)
	if err := w.WaitVerified(ctx, last); err != nil {
		t.Fatal(err)
	}
	sameTree(t, remoteTree(t, ctx, srv.url()), developerTree)
	// Evict, rename while cold, and read again only after the server agrees.
	w.mu.Lock()
	for _, n := range w.nodes {
		w.evictAll(n)
	}
	w.mu.Unlock()
	r, err := w.Change(drive.Operation{Kind: "rename", Path: "/pkg/app.js", To: "/pkg/main.js"})
	if err := w.WaitVerified(ctx, must(t, r, err)); err != nil {
		t.Fatal(err)
	}
	if after, _ := w.Stat("/pkg/main.js"); after.Inode != before.Inode {
		t.Fatal("rename changed identity")
	}
	want := map[string]string{}
	for p, v := range developerTree {
		want[p] = v
	}
	want["/pkg/main.js"] = want["/pkg/app.js"]
	delete(want, "/pkg/app.js")
	sameTree(t, localTree(t, ctx, w), want)
	modified, _ := w.Stat("/pkg/main.js")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	srv.stop()
	srv.start()
	w = openSet(t, ctx, srv.url(), dir)
	sameTree(t, localTree(t, ctx, w), want)
	if again, _ := w.Stat("/pkg/main.js"); again.ModifiedNs != modified.ModifiedNs {
		t.Fatal("mtime changed across restart")
	}
}

// Every frame, including renames, must be rebuilt from this Mac alone.
func TestWorksetNamespaceRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srv, dir := newRestartable(t), privatePath(t)
	w := openSet(t, ctx, srv.url(), dir)
	srv.http.Close()
	last := developerEdits(t, w)
	if s := waitState(t, w, "offline"); s.Verified != 0 || s.Pending != int(last) {
		t.Fatal(s)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	reader, _ := New(srv.url(), "synthetic", holdFixtureToken)
	images, err := inspectPending(ctx, reader, dir)
	if err != nil || reader.CacheStats().Requests != 0 || len(images) != 3 || !bytes.Equal(images["/pkg/app.js"].bytes(), []byte("second\x00")) {
		t.Fatal(err, len(images))
	}
	srv.stop()
	srv.drop.Store(1) // the first batch commits and its reply is lost
	srv.start()
	w = openSet(t, ctx, srv.url(), dir)
	waitState(t, w, "offline")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w = openSet(t, ctx, srv.url(), dir) // batch already landed
	if err := w.WaitVerified(ctx, last); err != nil {
		t.Fatal(err)
	}
	sameTree(t, localTree(t, ctx, w), developerTree)
	sameTree(t, remoteTree(t, ctx, srv.url()), developerTree)
	if rev := srv.peer.store.Status().Revision; rev != 2 { // the first frame went alone
		t.Fatal("two transactions expected", rev, last)
	}
}

func TestWorksetReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srv, dir := newRestartable(t), privatePath(t)
	w := openSet(t, ctx, srv.url(), dir)
	srv.drop.Store(1)
	r, err := w.Save(LocalEdit{Path: "/a", Create: true, Data: []byte("one")})
	must(t, r, err)
	waitState(t, w, "offline")
	srv.stop()
	if err := w.Reconnect(ctx); !errors.Is(err, ErrUnreachable) || w.Status().State() != "offline" {
		t.Fatal(err, w.Status())
	}
	// The hold does not expire, so work continues against the Mac journal.
	r, err = w.Save(LocalEdit{Path: "/a", Data: []byte("two")})
	last := must(t, r, err)
	if s := w.Status(); s.Verified != 0 || s.Pending != 2 {
		t.Fatal(s)
	}
	srv.start()
	if err := w.Reconnect(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.WaitVerified(ctx, last); err != nil {
		t.Fatal(err)
	}
	if s := w.Status(); s.State() != "synced" || s.JournalBytes != 0 || srv.posts.Load() != 3 || srv.peer.store.Status().Revision != 2 {
		t.Fatal(s, srv.posts.Load())
	}
	sameTree(t, remoteTree(t, ctx, srv.url()), map[string]string{"/a": fmt.Sprintf("file 600 %q %x", "", "two")})
}

// Any disagreement about ownership or history must block, keep the journal
// and never publish the retained frame.
func TestWorksetReconnectRefuses(t *testing.T) {
	for name, damage := range map[string]func(*testing.T, context.Context, *restartable){
		"lost ownership": func(t *testing.T, _ context.Context, s *restartable) { s.peer.key = "" },
		"other owner":    func(t *testing.T, _ context.Context, s *restartable) { s.peer.key = fmt.Sprintf("%064x", 7) },
		"foreign write": func(t *testing.T, ctx context.Context, s *restartable) {
			key := s.peer.key
			s.peer.key = ""
			c, _ := New(s.url(), "synthetic", holdFixtureToken)
			var out drive.Receipt
			if err := c.request(ctx, "POST", "mutations", []byte(`{"id":"foreign","expectedRevision":1,"ops":[{"kind":"create","path":"/foreign"}]}`), &out); err != nil {
				t.Fatal(err)
			}
			s.peer.key = key
		},
		"rollback": func(t *testing.T, _ context.Context, s *restartable) {
			store, err := drive.CreateJournal(filepath.Join(t.TempDir(), "older"), 64<<20)
			if err != nil {
				t.Fatal(err)
			}
			s.peer.store.Close()
			s.peer.store = store
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			srv, dir := newRestartable(t), privatePath(t)
			w := openSet(t, ctx, srv.url(), dir)
			r, err := w.Save(LocalEdit{Path: "/a", Create: true, Data: []byte("one")})
			if err := w.WaitVerified(ctx, must(t, r, err)); err != nil {
				t.Fatal(err)
			}
			srv.http.Close()
			r, err = w.Save(LocalEdit{Path: "/a", Data: []byte("two")})
			must(t, r, err)
			waitState(t, w, "offline")
			srv.start()
			damage(t, ctx, srv)
			posts, rev := srv.posts.Load(), srv.peer.store.Status().Revision
			if err := w.Reconnect(ctx); err == nil || errors.Is(err, ErrUnreachable) {
				t.Fatal(err)
			}
			s := waitState(t, w, "blocked")
			if s.Pending != 1 || s.JournalBytes == 0 || srv.posts.Load() != posts || srv.peer.store.Status().Revision != rev {
				t.Fatal("published or dropped", s)
			}
			if _, err := w.Save(LocalEdit{Path: "/b", Create: true}); err == nil {
				t.Fatal("accepted after a conflict")
			}
			data, _, _, err := w.Local("/a")
			if err != nil || string(data) != "two" {
				t.Fatal("local bytes lost", err)
			}
		})
	}
}

// A server that returns elsewhere resumes only on an explicit decision and
// with the original writer key.
func TestWorksetMovedServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srv, dir := newRestartable(t), privatePath(t)
	w := openSet(t, ctx, srv.url(), dir)
	srv.http.Close()
	r, err := w.Save(LocalEdit{Path: "/a", Create: true, Data: []byte("kept")})
	last := must(t, r, err)
	w.Close()
	srv.stop()
	srv.addr = "127.0.0.1:0"
	srv.start()
	if _, err := OpenWorkingSet(ctx, srv.url(), "synthetic", holdFixtureToken, dir); !errors.Is(err, ErrMoved) {
		t.Fatal(err)
	}
	for round := 0; round < 2; round++ { // the original identity stays pinned
		c, _ := New(srv.url(), "synthetic", holdFixtureToken)
		w, err = OpenClientSet(ctx, c, dir, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.WaitVerified(ctx, last); err != nil {
			t.Fatal(err)
		}
		w.Close()
	}
	sameTree(t, remoteTree(t, ctx, srv.url()), map[string]string{"/a": fmt.Sprintf("file 600 %q %x", "", "kept")})
	if srv.peer.acquires != 1 || srv.peer.store.Status().Revision != 1 {
		t.Fatal("reacquired or replayed twice", srv.peer.acquires)
	}
}

// A cold file renamed here cannot be read at its new name from a server that
// has not seen the rename. That is a wait, never a fault.
func TestWorksetColdRename(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srv, dir := newRestartable(t), privatePath(t)
	w := openSet(t, ctx, srv.url(), dir)
	r, err := w.Save(LocalEdit{Path: "/a", Create: true, Data: []byte("cold")})
	if err := w.WaitVerified(ctx, must(t, r, err)); err != nil {
		t.Fatal(err)
	}
	pause := func(err error) { w.mu.Lock(); w.offline = err; w.mu.Unlock() }
	pause(ErrUnreachable)
	r, err = w.Change(drive.Operation{Kind: "rename", Path: "/a", To: "/b"})
	last := must(t, r, err)
	w.mu.Lock()
	evicted := w.room(maxLocalHot)
	w.offline = nil // no signal, so the rename stays unsent
	w.mu.Unlock()
	if !evicted {
		t.Fatal("content the server holds was not evictable")
	}
	if err := w.Fetch(ctx, "/b"); !errors.Is(err, ErrCold) || w.Status().State() != "syncing" {
		t.Fatal(err, w.Status())
	}
	w.signal()
	if err := w.WaitVerified(ctx, last); err != nil {
		t.Fatal(err)
	}
	if err := w.Fetch(ctx, "/b"); err != nil {
		t.Fatal(err)
	}
	if data, _, _, err := w.Local("/b"); err != nil || string(data) != "cold" {
		t.Fatal(err)
	}
}

// Content the server holds must leave memory even while a later rename is
// queued, and the rename's readback must still compare that content.
func TestWorksetEvictsRenamed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srv, dir := newRestartable(t), privatePath(t)
	w := openSet(t, ctx, srv.url(), dir)
	data := bytes.Repeat([]byte("x"), 1000)
	r, err := w.Change(drive.Operation{Kind: "mkdir", Path: "/tmp", Mode: 0755})
	must(t, r, err)
	r, err = w.Save(LocalEdit{Path: "/tmp/f", Create: true, Data: data})
	if err := w.WaitVerified(ctx, must(t, r, err)); err != nil {
		t.Fatal(err)
	}
	srv.http.Close()
	r, err = w.Change(drive.Operation{Kind: "rename", Path: "/tmp", To: "/done"})
	must(t, r, err)
	r, err = w.Save(LocalEdit{Path: "/new", Create: true, Data: data})
	last := must(t, r, err)
	waitState(t, w, "offline")
	w.mu.Lock()
	f := w.find("/done/f")
	f.hash = "" // as when the rename was accepted before the first readback
	w.room(maxLocalHot)
	hot, kept, hash := w.hot, w.find("/new").resident(), f.hash
	w.mu.Unlock()
	if hot != len(data) || !kept || hash != hashOf(data) {
		t.Fatal("eviction", hot, kept, hash)
	}
	if _, _, _, err := w.Local("/done/f"); !errors.Is(err, ErrCold) {
		t.Fatal(err)
	}
	w.Close()
	srv.stop()
	srv.start()
	w = openSet(t, ctx, srv.url(), dir)
	if err := errors.Join(w.WaitVerified(ctx, last), w.Fetch(ctx, "/done/f")); err != nil {
		t.Fatal(err)
	}
	if got, _, _, err := w.Local("/done/f"); err != nil || !bytes.Equal(got, data) {
		t.Fatal("content", err)
	}
}
