package nfs3

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

type worksetRig struct {
	t       *testing.T
	ctx     context.Context
	url     string
	journal string
	down    atomic.Bool
	slow    atomic.Bool // an upload that takes until it is false
	set     *bridge.WorkingSet
	b       *WorksetBackend
	hot     int // highest seen
	waits   int
}

func newWorksetRig(t *testing.T, quota int64, limit time.Duration) *worksetRig {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(parent, 0700)
	store, err := drive.CreateJournal(filepath.Join(parent, "store"), quota)
	if err != nil {
		t.Fatal(err)
	}
	r := &worksetRig{t: t, ctx: ctx, journal: filepath.Join(parent, "journal")}
	held := heldStore(store, &r.down)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		for q.Method == "POST" && r.slow.Load() && q.Context().Err() == nil {
			time.Sleep(time.Millisecond)
		}
		held.ServeHTTP(w, q)
	}))
	r.url = api.URL
	r.open()
	t.Cleanup(func() {
		r.set.Close()
		api.Close()
		store.Close()
		cancel()
	})
	return r
}
func (r *worksetRig) open() {
	r.t.Helper()
	var err error
	if r.set, err = bridge.OpenWorkingSet(r.ctx, r.url, "synthetic", strings.Repeat("ab", 32), r.journal); err != nil {
		r.t.Fatal(err)
	}
	r.b = NewDetachedBackend([32]byte{1})
	r.b.Attach(r.set)
	r.b.deferred = true
}

// do repeats postponed calls, as the kernel does.
func (r *worksetRig) do(q Request) Result {
	r.t.Helper()
	if q.Proc == 7 {
		q.Count = uint32(len(q.Data))
	}
	for {
		out, code := r.b.Do(r.ctx, q)
		r.hot = max(r.hot, r.set.Status().HotBytes+int(r.b.Unsaved()))
		if code == 0 {
			return out
		}
		if code != jukebox || r.ctx.Err() != nil {
			r.t.Fatal("proc ", q.Proc, q.Name, " status ", code, " ", r.set.Status())
		}
		r.waits++
		time.Sleep(5 * time.Millisecond)
	}
}
func (r *worksetRig) sync() {
	r.t.Helper()
	if err := r.set.WaitVerified(r.ctx, r.set.Staged()); err != nil {
		r.t.Fatal(err, r.set.Status())
	}
}

// Native binaries of 96 and 40 MiB, together larger than all the memory a
// helper may use for content, written a little out of order as the kernel
// does. No write may need, or wait for, a whole resident file.
func TestWorksetNativeBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("moves 270 MiB, too slow with the race detector")
	}
	r := newWorksetRig(t, 1<<30, 80*time.Second)
	const part = 1 << 20
	sizes := []int{96<<20 + 12345, 40<<20 + 1}
	want := make([]byte, sizes[0])
	rand.New(rand.NewSource(1)).Read(want)
	begin := time.Now()
	var h [2][]byte
	for i := range h {
		h[i] = r.do(Request{Proc: 8, Handle: r.b.Root(), Name: fmt.Sprintf(".swc-%d", i)}).Handle
	}
	for at := 0; at < len(want); at += 4 * part {
		for i := range h {
			for _, k := range []int{1, 0, 3, 2} {
				if lo := at + k*part; lo < sizes[i] {
					r.do(Request{Proc: 7, Handle: h[i], Offset: uint64(lo), Data: want[lo:min(sizes[i], lo+part)]})
				}
			}
		}
	}
	for i := range h {
		r.do(Request{Proc: 21, Handle: h[i]})
		r.do(Request{Proc: 14, Handle: r.b.Root(), Name: fmt.Sprintf(".swc-%d", i), Other: r.b.Root(), NewName: fmt.Sprintf("swc-%d.node", i)})
	}
	saved := time.Since(begin)
	r.sync()
	synced := time.Since(begin)
	t.Logf("saved here in %v, synced in %v", saved, synced)

	// A patch of a file that is mostly cold, with the server away.
	r.down.Store(true)
	copy(want[50<<20+7:], "patched")
	before := r.waits
	r.do(Request{Proc: 7, Handle: h[0], Offset: 50<<20 + 7, Data: []byte("patched"), Stability: 2})
	if r.waits != before {
		t.Fatal("a write waited for bytes it does not need")
	}
	r.down.Store(false)
	for r.set.Status().State() != "synced" {
		if err := r.set.Reconnect(r.ctx); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := r.set.Close(); err != nil {
		t.Fatal(err)
	}
	r.open()
	for i, size := range sizes {
		for at := 0; at < size; at += part {
			end := min(size, at+part)
			out := r.do(Request{Proc: 6, Handle: h[i], Offset: uint64(at), Count: part})
			if got := out.Data; !bytes.Equal(got, want[at:end]) || out.EOF != (end == size) {
				t.Fatal("content of ", i, " at ", at)
			}
		}
	}
	if r.hot > 192<<20 {
		t.Fatal("content in memory ", r.hot>>20, " MiB")
	}
	t.Logf("read back after %v, at most %d MiB in memory, %d postponed calls", time.Since(begin), r.hot>>20, r.waits)
}

// Finder and copy tools keep metadata in ._ companions. They are ordinary
// files: created, renamed and removed beside their owner, never hidden.
func TestWorksetAppleDouble(t *testing.T) {
	r := newWorksetRig(t, 64<<20, 30*time.Second)
	mode := uint32(0755)
	root := r.b.Root()
	dir := r.do(Request{Proc: 9, Handle: root, Name: "photos", Mode: &mode}).Handle
	header := append([]byte{0, 5, 0x16, 7, 0, 2, 0, 0}, bytes.Repeat([]byte("com.apple.FinderInfo"), 200)...)
	const n = 150
	handles := map[string][]byte{}
	for i := range n {
		for _, name := range []string{fmt.Sprintf("p%d.jpg", i), fmt.Sprintf("._p%d.jpg", i)} {
			h := r.do(Request{Proc: 8, Handle: dir, Name: name, Exclusive: []byte("12345678")}).Handle
			r.do(Request{Proc: 7, Handle: h, Data: header[:100+i]})
			// Rewritten in place, attributes at the front and data behind.
			r.do(Request{Proc: 7, Handle: h, Offset: 3800, Data: []byte("resource")})
			r.do(Request{Proc: 21, Handle: h})
			handles[name] = h
		}
	}
	// A safe save replaces the file and its companion.
	for _, prefix := range []string{"", "._"} {
		r.do(Request{Proc: 14, Handle: dir, Name: prefix + "p0.jpg", Other: dir, NewName: prefix + "p1.jpg"})
		if _, code := r.b.Do(r.ctx, Request{Proc: 1, Handle: handles[prefix+"p1.jpg"]}); code != 70 {
			t.Fatal("replaced file is not stale ", code)
		}
		r.do(Request{Proc: 12, Handle: dir, Name: prefix + "p2.jpg"})
	}
	if _, code := r.b.Do(r.ctx, Request{Proc: 13, Handle: root, Name: "photos"}); code != 66 {
		t.Fatal("removed a directory with companions ", code)
	}
	check := func() {
		t.Helper()
		list := r.do(Request{Proc: 16, Handle: dir}).Entries
		seen := map[string]bool{}
		for _, e := range list {
			seen[strings.TrimPrefix(e.Path, "/photos/")] = true
		}
		if len(seen) != 2*(n-2) {
			t.Fatal(len(seen), " names")
		}
		for i := 3; i < n; i++ {
			for _, name := range []string{fmt.Sprintf("p%d.jpg", i), fmt.Sprintf("._p%d.jpg", i)} {
				want := append(append(bytes.Clone(header[:100+i]), make([]byte, 3700-i)...), "resource"...)
				if got := r.do(Request{Proc: 6, Handle: handles[name], Count: 65536}).Data; !seen[name] || !bytes.Equal(got, want) {
					t.Fatal(name, len(got))
				}
			}
		}
	}
	check()
	r.sync()
	r.set.Close()
	r.open() // now everything comes from the server
	check()
	for _, e := range r.do(Request{Proc: 16, Handle: dir}).Entries {
		r.do(Request{Proc: 12, Handle: dir, Name: filepath.Base(e.Path)})
	}
	r.do(Request{Proc: 13, Handle: root, Name: "photos"})
	r.sync()
}
