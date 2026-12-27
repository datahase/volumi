package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"volumi.local/server/drive"
)

func TestFetchAhead(t *testing.T) {
	t.Run("contents in listings", func(t *testing.T) { fetchAhead(t, false) })
	t.Run("older server", func(t *testing.T) { fetchAhead(t, true) })
}
func fetchAhead(t *testing.T, older bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	srv, dir := newRestartable(t), privatePath(t)
	var reads, lists, plain, packed atomic.Int32
	var broken, damage atomic.Bool
	var during atomic.Pointer[func()]
	proxy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, q *http.Request) {
		if older {
			q.URL.RawQuery = strings.ReplaceAll(q.URL.RawQuery, "&data=1", "")
		}
		if broken.Load() && reads.Load()+lists.Load() > 3 {
			panic(http.ErrAbortHandler)
		}
		switch q.URL.Path {
		case "/v1/read":
			reads.Add(1)
		case "/v1/list":
			lists.Add(1)
		case "/v1/stable-mutations":
			if q.Header.Get("Content-Encoding") == "gzip" {
				packed.Add(1)
			} else if q.ContentLength > 2048 {
				plain.Add(1)
			}
		}
		if q.URL.Path != "/v1/list" && q.URL.Path != "/v1/read" || !damage.Load() && during.Load() == nil {
			srv.peer.ServeHTTP(rw, q)
			return
		}
		q.Header.Del("Accept-Encoding")
		rec := httptest.NewRecorder()
		srv.peer.ServeHTTP(rec, q)
		out := rec.Body.Bytes()
		if damage.Load() { // valid base64 of other bytes
			out = bytes.Replace(out, []byte(`"data":"M`), []byte(`"data":"N`), 1)
		}
		if f := during.Load(); f != nil && bytes.Contains(out, []byte(`"data":"`)) && during.CompareAndSwap(f, nil) {
			(*f)()
		}
		rw.Write(out)
	}))
	defer proxy.Close()
	w := openSet(t, ctx, proxy.URL, dir)
	name := func(d, i int) string { return fmt.Sprintf("/d%d/f%02d", d, i) }
	body := func(d, i int) string { return strings.Repeat(fmt.Sprint(d, ":", i, ";"), 100+i) }
	for d := range 3 {
		r, err := w.Change(drive.Operation{Kind: "mkdir", Path: fmt.Sprint("/d", d), Mode: 0755})
		must(t, r, err)
		for i := range 40 {
			r, err = w.Save(LocalEdit{Path: name(d, i), Create: true, Data: []byte(body(d, i))})
			must(t, r, err)
		}
	}
	if err := w.WaitVerified(ctx, w.Status().Local); err != nil {
		t.Fatal(err)
	}
	if packed.Load() == 0 || plain.Load() != 0 {
		t.Fatal("compressed uploads ", packed.Load(), " plain ", plain.Load())
	}
	chill := func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, n := range w.nodes {
			w.evictAll(n)
		}
		w.ahead = ahead{}
		reads.Store(0)
		lists.Store(0)
	}
	read := func(p, want string) (hit bool) {
		t.Helper()
		if _, _, err := w.ReadAt(p, 0, 1<<20); err == nil {
			return true
		}
		if err := w.FetchAhead(ctx, p, 0, 1<<20); err != nil {
			t.Fatal(p, err)
		}
		data, _, err := w.ReadAt(p, 0, 1<<20)
		if err != nil || string(data) != want {
			t.Fatal(p, err)
		}
		return false
	}
	// In order: few waits, growing windows, across folders.
	chill()
	misses := 0
	for d := range 3 {
		for i := range 40 {
			if !read(name(d, i), body(d, i)) {
				misses++
			}
		}
	}
	if want := map[bool]int32{true: 120}[older]; misses > 4 || reads.Load() != want || lists.Load() > 16 {
		t.Fatal("misses ", misses, " reads ", reads.Load(), " lists ", lists.Load())
	}
	// A guess that nobody uses shrinks the window.
	chill()
	for _, i := range []int{39, 30, 20, 10, 5, 0} {
		read(name(2-i%3, i), body(2-i%3, i))
	}
	w.mu.Lock()
	size := w.ahead.size
	w.mu.Unlock()
	if size > aheadFirst/2 {
		t.Fatal("window ", size)
	}
	// Files with unsent changes are never replaced by the server's copy.
	chill()
	srv.http.Close()
	w.mu.Lock()
	w.offline = ErrUnreachable
	w.mu.Unlock()
	r, err := w.Save(LocalEdit{Path: name(0, 1), Data: []byte("NEW")})
	last := must(t, r, err)
	w.mu.Lock()
	w.offline = nil // no signal, so the change stays unsent
	w.mu.Unlock()
	read(name(0, 0), body(0, 0))
	if err := w.FetchAhead(ctx, name(0, 1), 0, 10); !errors.Is(err, ErrCold) && err != nil {
		t.Fatal(err)
	}
	w.signal()
	if err := w.WaitVerified(ctx, last); err != nil {
		t.Fatal(err)
	}
	read(name(0, 1), "NEW"+body(0, 1)[3:])
	// The connection breaks inside a window. Only an offline state remains.
	chill()
	broken.Store(true)
	for i := 0; i < 40 && w.Status().Offline == nil; i += 5 {
		w.FetchAhead(ctx, name(1, i+i%3), 0, 10)
	}
	if s := w.Status(); s.Offline == nil || s.Failure != nil {
		t.Fatalf("%+v", s)
	}
	broken.Store(false)
	if err := w.Reconnect(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		read(name(1, i), body(1, i))
	}
	w.mu.Lock()
	for _, n := range w.nodes {
		if n.coming {
			t.Fatal("a file stays marked")
		}
	}
	w.mu.Unlock()
	// A file rewritten while its old content is on the way keeps the new one.
	chill()
	rewrite := func() {
		r, err := w.Save(LocalEdit{Path: name(2, 0), Truncate: ptr(0), Data: []byte("REWRITTEN")})
		last = must(t, r, err)
	}
	during.Store(&rewrite)
	if err := w.FetchAhead(ctx, name(2, 0), 0, 10); err != nil && !errors.Is(err, ErrCold) {
		t.Fatal(err)
	}
	if data, _, err := w.ReadAt(name(2, 0), 0, 1<<20); err != nil || string(data) != "REWRITTEN" {
		t.Fatalf("%q %v", data, err)
	}
	if err := w.WaitVerified(ctx, last); err != nil {
		t.Fatal(err)
	}
	// Damaged content stops the drive and is never shown. A new set knows only
	// what the server listed.
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w = openSet(t, ctx, proxy.URL, dir)
	damage.Store(true)
	if err := w.FetchAhead(ctx, name(1, 0), 0, 10); err == nil {
		t.Fatal("damaged content was accepted")
	}
	if _, _, err := w.ReadAt(name(1, 0), 0, 10); err == nil || w.Status().Failure == nil {
		t.Fatal(err, w.Status().Failure)
	}
}
