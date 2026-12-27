package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"volumi.local/server/drive"
	"volumi.local/server/writequeue"
)

func openSet(t *testing.T, ctx context.Context, url, dir string) *WorkingSet {
	t.Helper()
	w, err := OpenWorkingSet(ctx, url, "synthetic", holdFixtureToken, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}
func assertImage(t *testing.T, w *WorkingSet, p string, want []byte, mode uint32, rev uint64) {
	t.Helper()
	data, m, r, err := w.Local(p)
	if err != nil || !bytes.Equal(data, want) || m != mode || r != rev {
		t.Fatalf("%s %d %o %d %v", p, len(data), m, r, err)
	}
}
func TestWorksetCrashWriter(t *testing.T) {
	if os.Getenv("VOLUMI_WORKSET_CHILD") != "writer" {
		t.Skip("subprocess only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	w := openSet(t, ctx, os.Getenv("VOLUMI_SET_URL"), os.Getenv("VOLUMI_SET_DIR"))
	if r, e := w.Save(LocalEdit{Path: "/file", Create: true, Data: []byte("abc")}); e != nil || r.Generation != 1 {
		t.Fatal(r, e)
	}
	// The first batch must hold only the first save, or the counts below differ.
	for _, e := os.Stat(os.Getenv("VOLUMI_SET_SENT")); e != nil; _, e = os.Stat(os.Getenv("VOLUMI_SET_SENT")) {
		if ctx.Err() != nil {
			t.Fatal("the first save was not sent")
		}
		time.Sleep(time.Millisecond)
	}
	mode := uint32(0755)
	if r, e := w.Save(LocalEdit{Path: "/file", Offset: 5, Data: []byte{255, 1}}, LocalEdit{Path: "/peer", Create: true, Data: []byte{0, 1}}); e != nil || r.Generation != 2 {
		t.Fatal(r, e)
	}
	if r, e := w.Save(LocalEdit{Path: "/file", Mode: &mode}); e != nil || r.Generation != 3 || w.Status().Pending != 3 {
		t.Fatal(r, e)
	}
	os.Exit(42) // no Close, no drain
}

func TestWorksetCrashAndLostReceipt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := privatePath(t)
	storePath, sent := filepath.Join(t.TempDir(), "store"), filepath.Join(t.TempDir(), "sent")
	store, err := drive.CreateJournal(storePath, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	g := &holdPeer{store: store}
	defer func() { g.store.Close() }()
	var phase, attempts atomic.Int32
	ready := make(chan struct{}, 1)
	unblock := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(unblock) }) }
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/stable-mutations" && r.Method == "POST" {
			switch phase.Load() {
			case 0:
				os.WriteFile(sent, nil, 0600)
				select {
				case <-unblock:
				case <-ctx.Done():
				}
				return
			case 1:
				select {
				case ready <- struct{}{}:
				default:
				}
				select {
				case <-unblock:
				case <-ctx.Done():
					return
				}
				attempts.Add(1)
				recorder := httptest.NewRecorder()
				g.ServeHTTP(recorder, r)
				if recorder.Code != 200 {
					t.Errorf("server commit %d", recorder.Code)
				}
				w.WriteHeader(503)
				return
			default:
				attempts.Add(1)
			}
		}
		g.ServeHTTP(w, r)
	}))
	defer api.Close()
	defer release()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorksetCrashWriter$")
	cmd.Env = append(os.Environ(), "VOLUMI_WORKSET_CHILD=writer", "VOLUMI_SET_URL="+api.URL, "VOLUMI_SET_DIR="+dir, "VOLUMI_SET_SENT="+sent)
	out, err := cmd.CombinedOutput()
	if err == nil || cmd.ProcessState.ExitCode() != 42 || store.Status().Revision != 0 {
		t.Fatal(err, string(out))
	}
	reader, e := New(api.URL, "synthetic", holdFixtureToken)
	if e != nil {
		t.Fatal(e)
	}
	recovered, e := inspectPending(ctx, reader, dir)
	if e != nil || len(recovered) != 2 || reader.CacheStats().Requests != 0 || !bytes.Equal(recovered["/file"].bytes(), []byte{'a', 'b', 'c', 0, 0, 255, 1}) || recovered["/file"].mode != 0755 || !bytes.Equal(recovered["/peer"].bytes(), []byte{0, 1}) {
		t.Fatal("offline images", e)
	}
	phase.Store(1)
	w := openSet(t, ctx, api.URL, dir)
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	want := []byte{'a', 'b', 'c', 0, 0, 255, 1}
	assertImage(t, w, "/file", want, 0755, 3)
	assertImage(t, w, "/peer", []byte{0, 1}, 0600, 2)
	if s := w.Status(); s.Verified != 0 || s.Pending != 3 || s.JournalBytes == 0 {
		t.Fatal(s)
	}
	release()
	if err := w.WaitVerified(ctx, 3); err == nil || store.Status().Revision != 1 || w.Status().Pending != 3 {
		t.Fatal("false ack", err, w.Status())
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	restart := func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if err := g.store.Close(); err != nil {
			t.Fatal(err)
		}
		g.store, err = drive.OpenExisting(storePath, 64<<20)
		if err != nil {
			t.Fatal(err)
		}
	}
	restart()
	phase.Store(2)
	w = openSet(t, ctx, api.URL, dir)
	if err := w.WaitVerified(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if s := w.Status(); s.Pending != 0 || s.JournalBytes != 0 || s.Verified != 3 || attempts.Load() != 3 {
		t.Fatal(s, attempts.Load())
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	restart()
	independent, err := New(api.URL, "synthetic", holdFixtureToken)
	if err != nil {
		t.Fatal(err)
	}
	defer independent.Close()
	for p, expected := range map[string]struct {
		data    []byte
		mode    uint32
		version uint64
		size    int
	}{"/file": {data: want, mode: 0755, version: 2, size: 7}, "/peer": {data: []byte{0, 1}, mode: 0600, version: 2, size: 2}} {
		e, err := independent.StatAtRevision(ctx, p, 2)
		if err != nil || e.Mode != expected.mode || e.Version != expected.version || e.Size != int64(expected.size) || e.Kind != "file" || e.Links != 1 {
			t.Fatal(e, err)
		}
		b, err := independent.Read(ctx, e, 0, expected.size)
		if err != nil || !bytes.Equal(b, expected.data) {
			t.Fatal(b, err)
		}
	}
	w = openSet(t, ctx, api.URL, dir)
	if err = w.Fetch(ctx, "/peer"); err != nil {
		t.Fatal(err)
	}
	assertImage(t, w, "/peer", []byte{0, 1}, 0600, 3)
	t.Log("child exit 42, 3 local changes, 3 sends of 2 batches, 2 server revisions, both images verified after restart")
}

func TestWorksetLimits(t *testing.T) {
	ctx, g, _, dir := holdFixture(t)
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/stable-mutations" && r.Method == "POST" {
			select {
			case <-gate:
			case <-ctx.Done():
				return
			}
		}
		g.ServeHTTP(w, r)
	}))
	defer srv.Close()
	defer close(gate)
	w := openSet(t, ctx, srv.URL, dir)
	defer w.Close()
	if other, err := OpenWorkingSet(ctx, srv.URL, "synthetic", holdFixtureToken, dir); err == nil {
		other.Close()
		t.Fatal("dual owner")
	}
	if _, err := w.Save(LocalEdit{Path: "/nested/x", Create: true}); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, p := range []string{"..", "/../oops", "/", "/x\x00"} {
		if _, err := w.Save(LocalEdit{Path: p, Create: true}); !errors.Is(err, os.ErrInvalid) {
			t.Fatal(p, err)
		}
	}
	w.reserve = func(*os.File) error { return syscall.ENOSPC }
	if _, err := w.Save(LocalEdit{Path: "/f", Create: true}); !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	w.reserve = metadataReserve
	if _, err := w.Save(LocalEdit{Path: "/a", Create: true}, LocalEdit{Path: "/b"}); !errors.Is(err, os.ErrNotExist) || w.Status().Local != 0 {
		t.Fatal(err)
	}
	const limit = 20
	w.limit = limit
	for i := 0; i < limit; i++ {
		data := []byte{byte(i)}
		if _, err := w.Save(LocalEdit{Path: "/f", Create: i == 0, Data: data}); err != nil {
			t.Fatal(err)
		}
		data[0] = 99
	}
	if _, err := w.Save(LocalEdit{Path: "/f", Data: []byte{100}}); !errors.Is(err, writequeue.ErrFull) {
		t.Fatal(err)
	}
	assertImage(t, w, "/f", []byte{limit - 1}, 0600, limit)
	if g.store.Status().Revision != 0 || w.Status().Verified != 0 {
		t.Fatal("unpublished")
	}
}

func TestWorksetTiming(t *testing.T) {
	ctx, g, _, dir := holdFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path != "/v1/hold" {
			time.Sleep(20 * time.Millisecond)
		}
		g.ServeHTTP(w, r)
	}))
	defer srv.Close()
	w := openSet(t, ctx, srv.URL, dir)
	defer w.Close()
	start := time.Now()
	mode := uint32(0755)
	data := bytes.Repeat([]byte{0, 12, 255}, 1024)
	for i := 0; i < 8; i++ {
		p := fmt.Sprintf("/unit%d", i)
		for _, e := range []LocalEdit{{Path: p, Create: true}, {Path: p, Mode: &mode}, {Path: p, Data: data}} {
			if _, err := w.Save(e); err != nil {
				t.Fatal(err)
			}
		}
		assertImage(t, w, p, data, mode, uint64(3*i+3))
	}
	local := time.Since(start)
	s := w.Status()
	if err := w.WaitVerified(ctx, 24); err != nil {
		t.Fatal(err, w.Status())
	}
	t.Log("separate saves", local, "pending at return", s.Pending, "journal bytes", s.JournalBytes, "verified", time.Since(start))
	start = time.Now()
	var edits []LocalEdit
	for i := 0; i < 8; i++ {
		edits = append(edits, LocalEdit{Path: fmt.Sprintf("/group%d", i), Create: true, Mode: &mode, Data: data})
	}
	if _, err := w.Save(edits...); err != nil {
		t.Fatal(err)
	}
	local = time.Since(start)
	if err := w.WaitVerified(ctx, 25); err != nil {
		t.Fatal(err)
	}
	t.Log("explicit transaction", local, "verified", time.Since(start))
}

func TestWorksetStrictTiming(t *testing.T) {
	ctx, g, _, dir := holdFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path != "/v1/hold" {
			time.Sleep(20 * time.Millisecond)
		}
		g.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := openHolder(t, ctx, srv.URL, dir)
	if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := c.EnableMetadataWindow(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	mode := uint32(0755)
	data := bytes.Repeat([]byte{0, 12, 255}, 1024)
	var rev uint64
	for i := 0; i < 8; i++ {
		p := fmt.Sprintf("/unit%d", i)
		for _, op := range []drive.Operation{{Kind: "create", Path: p, Mode: 0600}, {Kind: "setattr", Path: p, SetMode: &mode}, {Kind: "write", Path: p, Data: data}} {
			if _, err := c.ApplyWithPost(ctx, rev, op, false); err != nil {
				t.Fatal(err)
			}
			rev++
		}
	}
	saved := time.Since(start)
	if err := c.Stable(ctx, rev); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		e, err := c.StatAtRevision(ctx, fmt.Sprintf("/unit%d", i), rev)
		if err != nil || e.Mode != mode || e.Size != 3072 {
			t.Fatal(err, e)
		}
		b, err := c.Read(ctx, e, 0, 3072)
		if err != nil || !bytes.Equal(b, data) {
			t.Fatal(err)
		}
	}
	t.Log("strict receipt", saved, "verified with one final barrier", time.Since(start))
}

func TestWorksetRetainsBadReadback(t *testing.T) {
	ctx, g, _, dir := holdFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/list" {
			reply := httptest.NewRecorder()
			r.Header.Del("Accept-Encoding")
			g.ServeHTTP(reply, r)
			fmt.Fprint(w, strings.Replace(reply.Body.String(), hashOf([]byte{1}), hashOf([]byte{2}), 1))
			return
		}
		g.ServeHTTP(w, r)
	}))
	defer srv.Close()
	w := openSet(t, ctx, srv.URL, dir)
	defer w.Close()
	r, err := w.Save(LocalEdit{Path: "/one", Create: true, Data: []byte{1}})
	if err != nil {
		t.Fatal(err)
	}
	if err = w.WaitVerified(ctx, r.Generation); err == nil || w.Status().Pending != 1 || w.Status().JournalBytes == 0 || w.Status().Verified != 0 || g.store.Status().Revision != 1 {
		t.Fatal(err, w.Status())
	}
	assertImage(t, w, "/one", []byte{1}, 0600, 1)
	if _, err = w.Save(LocalEdit{Path: "/two", Create: true}); err == nil {
		t.Fatal("accepted after failure")
	}
}

func TestWorksetConcurrent(t *testing.T) {
	ctx, _, url, dir := holdFixture(t)
	w := openSet(t, ctx, url, dir)
	defer w.Close()
	var group sync.WaitGroup
	for i := 0; i < 8; i++ {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			p := fmt.Sprintf("/item%d", i)
			r, err := w.Save(LocalEdit{Path: p, Create: true, Data: []byte{byte(i)}})
			if err != nil {
				t.Error(err)
				return
			}
			b, _, v, e := w.Local(p)
			if e != nil || v != r.Generation || !bytes.Equal(b, []byte{byte(i)}) {
				t.Error(e, v)
			}
		}(i)
	}
	group.Wait()
	if err := w.WaitVerified(ctx, 8); err != nil {
		t.Fatal(err)
	}
	if w.Status().HotBytes != 8 || w.Status().Pending != 0 {
		t.Fatal(w.Status())
	}
}

func TestWorksetCleanOnly(t *testing.T) {
	// Exercise the actual victim selector without allocating the real budget.
	w := newSet()
	dirty, clean := &localNode{id: 2, mode: 0600, version: 2, size: 1}, &localNode{id: 3, mode: 0600, version: 1, size: 1}
	dirty.chunks, clean.chunks = []chunk{{data: []byte{1}, gen: 2}}, []chunk{{data: []byte{2}, gen: 1}}
	w.attach(dirty, w.nodes[rootID], "dirty")
	w.attach(clean, w.nodes[rootID], "clean")
	w.verified, w.hot = 1, maxLocalHot
	if !w.room(1) || w.room(2) {
		t.Fatal("dirty eviction")
	}
	assertImage(t, w, "/dirty", []byte{1}, 0600, 2)
	if _, _, _, err := w.Local("/clean"); !errors.Is(err, ErrCold) {
		t.Fatal(err)
	}
}

// A server that still lists a removed name has not applied the removal.
func TestWorksetRetainsBadRemoval(t *testing.T) {
	ctx, g, _, dir := holdFixture(t)
	var stale atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := httptest.NewRecorder()
		r.Header.Del("Accept-Encoding")
		g.ServeHTTP(reply, r)
		body := reply.Body.String()
		if r.URL.Path == "/v1/list" && strings.Contains(body, `"/gone"`) {
			stale.Store(body)
		} else if old, ok := stale.Load().(string); ok && r.URL.Path == "/v1/list" {
			body = strings.Replace(old, `"revision":1`, `"revision":2`, 1)
		}
		w.WriteHeader(reply.Code)
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	w := openSet(t, ctx, srv.URL, dir)
	r, err := w.Save(LocalEdit{Path: "/gone", Create: true})
	if err := w.WaitVerified(ctx, must(t, r, err)); err != nil {
		t.Fatal(err)
	}
	r, err = w.Change(drive.Operation{Kind: "unlink", Path: "/gone"})
	if err := w.WaitVerified(ctx, must(t, r, err)); err == nil || w.Status().Pending != 1 || w.Status().State() != "blocked" {
		t.Fatal(err, w.Status())
	}
}
