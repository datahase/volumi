package nfs3

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// A strict mount has no local queue. A WRITE answered with success is on the
// server's disk, and a lost answer never needs a new mount.
func TestStrictWrite(t *testing.T) {
	const (
		healthy = iota
		away    // nothing arrives
		mute    // the change does not arrive, questions do
		deaf    // the change is applied, answers about it are lost
	)
	wait := outageWait
	defer func() { outageWait = wait }()
	for _, inspect := range []bool{false, true} {
		outageWait = 0
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(err)
		must(os.Chmod(dir, 0700))
		store, err := drive.CreateJournal(filepath.Join(dir, "store"), 8<<20)
		must(err)
		defer store.Close()
		var mode, barriers, posts atomic.Int64
		var old atomic.Bool
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if m := mode.Load(); m == away || m == mute && r.Method == "POST" {
				panic(http.ErrAbortHandler)
			}
			if r.URL.Path == "/v1/stable" {
				barriers.Add(1)
			}
			if r.Method == "POST" {
				posts.Add(1)
			}
			rec := httptest.NewRecorder()
			store.ServeHTTP(rec, r)
			if mode.Load() == deaf && strings.HasPrefix(r.URL.Path, "/v1/mutations") {
				panic(http.ErrAbortHandler)
			}
			for k, v := range rec.Header() {
				if !old.Load() || k != drive.SyncedHeader {
					w.Header()[k] = v
				}
			}
			w.WriteHeader(rec.Code)
			w.Write(rec.Body.Bytes())
		}))
		defer api.Close()
		c, err := bridge.New(api.URL, "workspace", "synthetic")
		must(err)
		defer c.Close()
		must(c.Open(ctx, filepath.Join(dir, "journal"), false))
		b, root, err := NewDriveBackend(ctx, c)
		must(err)
		b.inspect = inspect
		do := func(want uint32, r Request) Result {
			t.Helper()
			r.Count = max(r.Count, uint32(len(r.Data)))
			out, code := b.Do(ctx, r)
			if code != want {
				t.Fatalf("inspect %v procedure %d: status %d, want %d", inspect, r.Proc, code, want)
			}
			return out
		}
		check := func(name, want string) {
			t.Helper()
			e, err := c.Stat(ctx, name)
			must(err)
			got, err := c.Read(ctx, e, 0, int(e.Size))
			must(err)
			if string(got) != want {
				t.Fatalf("%s holds %q, want %q", name, got, want)
			}
		}
		f := do(0, Request{Proc: 8, Handle: root, Name: "f"})
		write := func(text string, stability uint32) Request {
			return Request{Proc: 7, Handle: f.Handle, Data: []byte(text), Stability: stability}
		}
		// The usual case: success is final, for a WRITE of either kind, at no
		// extra request.
		for _, stability := range []uint32{0, 2} {
			if !do(0, write("one", stability)).Synced || barriers.Load() != 0 {
				t.Fatal("a synced receipt needs no COMMIT and no barrier", stability, barriers.Load())
			}
		}
		// A server that does not say so gets the old, separate barrier. The one
		// WRITE sent before that is known must still pass a barrier itself.
		old.Store(true)
		if !do(0, write("two", 2)).Synced || barriers.Load() != 1 {
			t.Fatal("no barrier after an unsynced receipt", barriers.Load())
		}
		if do(0, write("two", 0)).Synced || !do(0, write("two", 2)).Synced || barriers.Load() != 2 {
			t.Fatal("unproven WRITE claimed to be on disk", barriers.Load())
		}
		do(0, Request{Proc: 21, Handle: f.Handle})
		old.Store(false)
		// The network fails before or after the change arrives. The kernel is
		// told to repeat, nothing is called done, and later changes wait too.
		for i, broken := range []int64{mute, deaf, away} {
			text := strings.Repeat("x", i+5)
			start := posts.Load()
			mode.Store(broken)
			do(jukebox, write(text, 0))
			want := "pending"
			if broken == away {
				want = "idle" // nothing was sent yet
			}
			if state, _ := c.VerifiedState(); state != want {
				t.Fatal("lost answer recorded as", state, inspect, broken)
			}
			do(jukebox, write(text, 0))
			do(jukebox, Request{Proc: 8, Handle: root, Name: "later"})
			if broken != away {
				do(jukebox, Request{Proc: 21, Handle: f.Handle})
			}
			mode.Store(healthy)
			do(0, write(text, 0))
			check("/f", text)
			if state, _ := c.VerifiedState(); state != "idle" {
				t.Fatal("not settled:", state)
			}
			// Once for the lost change, once for the repeated WRITE.
			n := posts.Load() - start
			if broken == away {
				n++
			}
			if n != 2 {
				t.Fatal("requests sent", n)
			}
		}
		mode.Store(deaf)
		do(jukebox, Request{Proc: 8, Handle: root, Name: "opened", Unchecked: true})
		mode.Store(healthy)
		do(0, Request{Proc: 8, Handle: root, Name: "opened", Unchecked: true})
		// A short outage is over before the kernel hears of it.
		outageWait = 20 * time.Second
		mode.Store(mute)
		time.AfterFunc(200*time.Millisecond, func() { mode.Store(healthy) })
		do(0, write("shorter", 0))
		check("/f", "shorter")
		// Neither does a question, until the outage has lasted a while.
		mode.Store(away)
		time.AfterFunc(200*time.Millisecond, func() { mode.Store(healthy) })
		do(0, Request{Proc: 3, Handle: root, Name: "f"})
		outageWait = 100 * time.Millisecond
		mode.Store(away)
		do(jukebox, Request{Proc: 3, Handle: root, Name: "f"})
		time.Sleep(3 * outageWait)
		began := time.Now()
		do(5, Request{Proc: 3, Handle: root, Name: "f"})
		if waited := time.Since(began); waited > outageWait/2 {
			t.Fatal("a lasting outage hangs every lookup", waited)
		}
		mode.Store(healthy)
		do(0, Request{Proc: 3, Handle: root, Name: "f"})
		outageWait = 0
		// A change that is not safe to repeat is an error, and applied at most once.
		mode.Store(deaf)
		do(5, Request{Proc: 12, Handle: root, Name: "f"})
		mode.Store(healthy)
		do(0, Request{Proc: 9, Handle: root, Name: "d"}) // settles the removal
		do(2, Request{Proc: 3, Handle: root, Name: "f"})
		f = do(0, Request{Proc: 8, Handle: root, Name: "f"})
		// Another writer came first. The lost change is not forced on top, and
		// the drive refuses further changes with an error the program sees.
		mode.Store(mute)
		do(jukebox, write("mine", 0))
		mode.Store(healthy)
		body := bytes.NewReader([]byte(`{"id":"` + strings.Repeat("a", 32) + `","expectedRevision":` + strconv.FormatUint(store.Status().Revision, 10) + `,"ops":[{"kind":"write","path":"/f","data":"dGhlaXJz"}]}`))
		rec := httptest.NewRecorder()
		store.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/mutations", body))
		if rec.Code != 200 {
			t.Fatal(rec.Code, rec.Body)
		}
		for range 2 {
			if _, code := b.Do(ctx, Request{Proc: 7, Handle: f.Handle, Data: []byte("mine"), Count: 4}); code == 0 || code == jukebox {
				t.Fatal("conflict hidden:", code)
			}
		}
		check("/f", "theirs")
	}
}
