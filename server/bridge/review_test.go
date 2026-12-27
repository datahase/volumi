package bridge

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"volumi.local/server/drive"
	"volumi.local/server/writequeue"
)

func acked(t *testing.T) func(MacReceipt, error) uint64 {
	return func(r MacReceipt, err error) uint64 { t.Helper(); return must(t, r, err) }
}

// The mode change and the write reach the server in one batch. Its copy is
// still read-only then, so the batch has to unlock it first.
func TestWorksetUnlockThenWrite(t *testing.T) {
	ctx, _, url, dir := holdFixture(t)
	w := openSet(t, ctx, url, dir)
	if err := w.WaitVerified(ctx, acked(t)(w.Save(LocalEdit{Path: "/a", Create: true, Data: []byte("old"), Mode: ptr(uint32(0444))}))); err != nil {
		t.Fatal(err)
	}
	w.network.Lock() // both frames are waiting when the next batch forms
	acked(t)(w.Save(LocalEdit{Path: "/a", Mode: ptr(uint32(0600))}))
	gen := acked(t)(w.Save(LocalEdit{Path: "/a", Data: []byte("new")}))
	w.network.Unlock()
	if err := w.WaitVerified(ctx, gen); err != nil {
		t.Fatal(err, w.Status())
	}
	if got := remoteTree(t, ctx, url)["/a"]; !strings.HasSuffix(got, "6e6577") {
		t.Fatal(got)
	}
}

// The memory estimate may never be lower than what an edit really adds, or a
// restart refuses its own journal.
func TestCostBoundsResize(t *testing.T) {
	sizes := []int{0, 1, 100, chunkSize, chunkSize + 1, zeroFill, zeroFill + 1, 2*zeroFill + 7}
	for _, old := range sizes {
		for _, cut := range append([]int{-1}, sizes...) {
			for _, off := range sizes {
				for _, length := range []int{0, 1, chunkSize} {
					w := newSet()
					n := &localNode{id: 2}
					n.setCold(old, 1)
					var truncate *int
					size := old
					if cut >= 0 {
						truncate, size = &cut, cut
					}
					if length > 0 {
						size = max(size, off+length)
					}
					cost := n.cost(truncate, size, off, length)
					if truncate != nil {
						w.resize(n, cut, 2)
					}
					if length > 0 {
						w.splice(n, off, make([]byte, length), 2)
					}
					if w.hot > cost {
						t.Fatalf("old %d cut %d off %d length %d: %d > %d", old, cut, off, length, w.hot, cost)
					}
				}
			}
		}
	}
}

// A batch landed, its reply was lost and the helper restarted. The server's
// listing must be compared with the journal, not with itself.
func TestWorksetChecksLandedBatch(t *testing.T) {
	for _, lie := range []bool{false, true} {
		ctx, g, _, dir := holdFixture(t)
		var phase atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reply := httptest.NewRecorder()
			r.Header.Del("Accept-Encoding")
			g.ServeHTTP(reply, r)
			if phase.Load() == 1 && r.URL.Path == "/v1/stable-mutations" && r.Method == "POST" {
				phase.Store(2)
			}
			if phase.Load() == 2 { // committed, but no answer arrives
				w.WriteHeader(503)
				return
			}
			body := reply.Body.String()
			if lie && phase.Load() == 3 {
				body = strings.ReplaceAll(body, hashOf([]byte("important")), hashOf([]byte("corrupted")))
			}
			w.WriteHeader(reply.Code)
			w.Write([]byte(body))
		}))
		defer srv.Close()
		w := openSet(t, ctx, srv.URL, dir)
		acked(t)(w.Change(drive.Operation{Kind: "mkdir", Path: "/old", Mode: 0700}))
		gen := acked(t)(w.Save(LocalEdit{Path: "/kept", Create: true, Data: []byte("0123456789")}))
		if err := w.WaitVerified(ctx, gen); err != nil {
			t.Fatal(err)
		}
		w.network.Lock()
		acked(t)(w.Change(drive.Operation{Kind: "rename", Path: "/old", To: "/dir"}))
		acked(t)(w.Change(drive.Operation{Kind: "mkdir", Path: "/dir/deep", Mode: 0700}))
		acked(t)(w.Save(LocalEdit{Path: "/dir/deep/a", Create: true, Data: []byte("important")}))
		acked(t)(w.Save(LocalEdit{Path: "/kept", Offset: 3, Data: []byte("x")}))
		gen = acked(t)(w.Save(LocalEdit{Path: "/kept", Mode: ptr(uint32(0644))}))
		phase.Store(1)
		w.network.Unlock()
		if err := w.WaitVerified(ctx, gen); !errors.Is(err, ErrUnreachable) {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		phase.Store(3)
		w = openSet(t, ctx, srv.URL, dir)
		if w.landed == nil {
			t.Fatal("nothing to compare the landed batch with")
		}
		err := w.WaitVerified(ctx, gen)
		if s := w.Status(); lie && (!errors.Is(err, ErrUpstream) || s.Pending == 0) || !lie && (err != nil || s.Pending != 0) {
			t.Fatal(lie, err, s)
		}
	}
}

// Two names of one older file look like two files in the journal. Comparing
// either with the server's listing once blocked a healthy drive.
func TestWorksetLandedHardLinks(t *testing.T) {
	for _, dropped := range []bool{false, true} {
		ctx, g, _, dir := holdFixture(t)
		var phase atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if phase.Load() == 2 { // committed, but no answer arrives
				w.WriteHeader(503)
				return
			}
			reply := httptest.NewRecorder()
			r.Header.Del("Accept-Encoding")
			g.ServeHTTP(reply, r)
			if r.URL.Path == "/v1/stable-mutations" && r.Method == "POST" && phase.CompareAndSwap(1, 2) {
				w.WriteHeader(503)
				return
			}
			w.WriteHeader(reply.Code)
			w.Write(reply.Body.Bytes())
		}))
		defer srv.Close()
		w := openSet(t, ctx, srv.URL, dir)
		acked(t)(w.Save(LocalEdit{Path: "/a", Create: true, Data: []byte("0123456789")}))
		gen := acked(t)(w.Change(drive.Operation{Kind: "link", Path: "/a", To: "/b"}))
		if err := w.WaitVerified(ctx, gen); err != nil {
			t.Fatal(err)
		}
		w.network.Lock()
		acked(t)(w.Save(LocalEdit{Path: "/a", Data: []byte("first")}))
		acked(t)(w.Change(drive.Operation{Kind: "rename", Path: "/a", To: "/c"})) // frames now name it /b
		gen = acked(t)(w.Save(LocalEdit{Path: "/b", Data: []byte("second, and longer")}))
		if dropped {
			gen = acked(t)(w.Change(drive.Operation{Kind: "unlink", Path: "/b"}))
		}
		phase.Store(1)
		w.network.Unlock()
		if err := w.WaitVerified(ctx, gen); !errors.Is(err, ErrUnreachable) {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		phase.Store(3)
		w = openSet(t, ctx, srv.URL, dir)
		if err := w.WaitVerified(ctx, gen); err != nil {
			t.Fatal(dropped, err)
		}
	}
}

// The file moved, or lost its journal name, before its bytes were compared.
func TestWorksetChecksMovedFiles(t *testing.T) {
	for _, move := range []string{"directory", "link"} {
		ctx, g, _, dir := holdFixture(t)
		sent, resume := make(chan struct{}), make(chan struct{})
		var armed atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/stable-mutations" && r.Method == "POST" && armed.CompareAndSwap(true, false) {
				close(sent)
				<-resume
			}
			reply := httptest.NewRecorder()
			r.Header.Del("Accept-Encoding")
			g.ServeHTTP(reply, r)
			w.WriteHeader(reply.Code)
			w.Write([]byte(strings.ReplaceAll(reply.Body.String(), hashOf([]byte("payload")), hashOf([]byte("corrupt")))))
		}))
		defer srv.Close()
		w := openSet(t, ctx, srv.URL, dir)
		acked(t)(w.Change(drive.Operation{Kind: "mkdir", Path: "/tmp", Mode: 0700}))
		acked(t)(w.Save(LocalEdit{Path: "/tmp/f", Create: true}))
		if err := w.WaitVerified(ctx, acked(t)(w.Change(drive.Operation{Kind: "link", Path: "/tmp/f", To: "/other"}))); err != nil {
			t.Fatal(err)
		}
		armed.Store(true)
		acked(t)(w.Save(LocalEdit{Path: "/tmp/f", Data: []byte("payload")}))
		<-sent
		op := drive.Operation{Kind: "rename", Path: "/tmp", To: "/done"}
		if move == "link" {
			op = drive.Operation{Kind: "unlink", Path: "/tmp/f"}
		}
		gen := acked(t)(w.Change(op))
		close(resume)
		if err := w.WaitVerified(ctx, gen); !errors.Is(err, ErrUpstream) {
			t.Fatal(move, " was never compared ", err)
		}
	}
}

// A full Mac disk freezes the queue. That is not an unreachable server.
func TestFrozenQueueIsNotOffline(t *testing.T) {
	if retryLater(errors.Join(writequeue.ErrUncertain, syscall.ENOSPC)) || !retryLater(errors.Join(errRejected, syscall.ENOSPC)) || !retryLater(ErrUnreachable) {
		t.Fatal("classification")
	}
}

// Asking first and approving the retry later is the documented recovery. The
// server's plain "no such receipt" must not cost the hold.
func TestDurableHoldInspectThenRetry(t *testing.T) {
	ctx, g, url, dir := holdFixture(t)
	c := openHolder(t, ctx, url, dir)
	if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
		t.Fatal(err)
	}
	g.set("pending")
	if err := c.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/one", Data: []byte("payload")}); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	g.set("")
	c = openHolder(t, ctx, url, dir)
	if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := c.Reconcile(ctx, false); !errors.Is(err, ErrPending) || !c.Held() {
		t.Fatal(err, c.Held())
	}
	if err := c.Reconcile(ctx, true); err != nil || !c.Held() {
		t.Fatal(err, c.Held())
	}
	e, err := c.StatAtRevision(ctx, "/one", 1)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := c.Read(ctx, e, 0, 7); err != nil || !bytes.Equal(data, []byte("payload")) {
		t.Fatal(err)
	}
}

// A refusal by the gateway settles a first attempt. It cannot settle a retry,
// because the first attempt may have been committed.
func TestRefusedAttempt(t *testing.T) {
	for status, code := range map[int]string{401: "EAUTH", 409: "EHELD"} {
		ctx, g, _, dir := holdFixture(t)
		var refuse, lose atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reply := httptest.NewRecorder()
			r.Header.Del("Accept-Encoding")
			switch {
			case refuse.Load() && r.Method == "POST":
				w.WriteHeader(status)
				w.Write([]byte(`{"error":"` + code + `"}` + "\n"))
			case refuse.Load():
				w.WriteHeader(status)
			case lose.Load() && strings.HasPrefix(r.URL.Path, "/v1/mutations"):
				g.ServeHTTP(reply, r)
				w.WriteHeader(503)
			default:
				g.ServeHTTP(w, r)
			}
		}))
		defer srv.Close()
		c, err := New(srv.URL, "synthetic", holdFixtureToken)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err = c.Open(ctx, dir, false); err != nil {
			t.Fatal(err)
		}
		state := func(want string) string {
			t.Helper()
			got, id, err := PendingID(dir, "synthetic")
			if err != nil || got != want {
				t.Fatal(code, got, want, err)
			}
			return id
		}
		mkdir := func(p string) drive.Operation { return drive.Operation{Kind: "mkdir", Path: p, Mode: 0700} }
		refuse.Store(true)
		if err = c.Apply(ctx, 0, mkdir("/a")); !errors.Is(err, os.ErrPermission) || errors.Is(err, ErrPending) {
			t.Fatal(code, err)
		}
		state("idle")
		refuse.Store(false)
		lose.Store(true)
		if err = c.Apply(ctx, 0, mkdir("/b")); !errors.Is(err, ErrPending) {
			t.Fatal(code, err)
		}
		id := state("pending")
		lose.Store(false)
		refuse.Store(true)
		if err = c.RetryID(ctx, id); !errors.Is(err, ErrPending) || state("pending") != id {
			t.Fatal(code, err)
		}
		refuse.Store(false)
		if err = c.RetryID(ctx, id); err != nil {
			t.Fatal(code, err)
		}
		state("idle")
	}
}

func TestReleaseSet(t *testing.T) {
	ctx, g, url, dir := holdFixture(t)
	client := func() *Client {
		c, err := New(url, "synthetic", holdFixtureToken)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	w := openSet(t, ctx, url, dir)
	gen := acked(t)(w.Save(LocalEdit{Path: "/a", Create: true, Data: []byte("synced")}))
	if err := w.WaitVerified(ctx, gen); err != nil {
		t.Fatal(err)
	}
	beside := client()
	if err := ReleaseSet(ctx, beside, dir, false); err == nil {
		t.Fatal("released under a live helper")
	}
	w.network.Lock()
	acked(t)(w.Save(LocalEdit{Path: "/b", Create: true, Data: []byte("only here")}))
	g.set("revoked")
	w.network.Unlock()
	w.Close()
	g.set("")
	if err := ReleaseSet(ctx, client(), dir, false); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	if _, n, _ := g.counts(); n != 0 {
		t.Fatal("the server was asked to release unsynced work")
	}
	w = openSet(t, ctx, url, dir)
	if err := w.WaitVerified(ctx, gen+1); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	g.set("before-release")
	if err := ReleaseSet(ctx, client(), dir, false); err == nil {
		t.Fatal("lost reply")
	}
	g.set("")
	for range 2 {
		if err := ReleaseSet(ctx, client(), dir, false); err != nil {
			t.Fatal(err)
		}
	}
	c := client()
	defer c.Close()
	if err := c.Open(ctx, privatePath(t), false); err != nil {
		t.Fatal(err)
	}
	if err := c.Apply(ctx, g.store.Status().Revision, drive.Operation{Kind: "unlink", Path: "/b"}); err != nil {
		t.Fatal("ordinary writer", err)
	}
}

func TestFullIsNotOffline(t *testing.T) {
	if s := (LocalStatus{Pending: 1, Offline: errors.Join(errRejected, syscall.ENOSPC)}).State(); s != "full" {
		t.Fatal(s)
	}
}

// The app reads the status while the helper writes.
func TestStatusBesideWriter(t *testing.T) {
	dir := privatePath(t)
	j, err := openJournal(dir, "synthetic", "http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	defer j.directory.Close()
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
				if err := j.publish(record{Workspace: "synthetic", State: "idle"}); err != nil {
					done <- err
					return
				}
			}
		}
	}()
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
		if state, err := Status(dir, "synthetic"); err != nil || state != "idle" {
			t.Error(state, err)
			break
		}
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
