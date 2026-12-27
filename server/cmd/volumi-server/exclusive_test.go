package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/nfs3"
)

// A strict mount that is the only writer: nothing is promised before the
// server has it, and no outage, dead helper or lost answer locks the drive.
func TestExclusiveStrict(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	root := filepath.Join(t.TempDir(), "test-server")
	if err := initialize(root, 32<<20); err != nil {
		t.Fatal(err)
	}
	cfg, err := readConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	g, store := openFixtureGateway(t, root, cfg)
	token, other := pairFixture(t, root)["token"], pairFixture(t, root)["token"]
	var requests atomic.Int64
	var deaf atomic.Value // the answer to this route is lost
	deaf.Store("")
	var away atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if away.Load() {
			panic(http.ErrAbortHandler)
		}
		if p := deaf.Load().(string); p != "" && strings.HasPrefix(r.URL.Path, p) && r.Method == "POST" {
			g.ServeHTTP(httptest.NewRecorder(), r)
			deaf.Store("")
			panic(http.ErrAbortHandler)
		}
		g.ServeHTTP(w, r)
	}))
	defer api.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(err)
	must(os.Chmod(dir, 0700))
	journal := filepath.Join(dir, "journal")
	connect := func() (*bridge.Client, error) { return bridge.New(api.URL, cfg.Workspace, token) }
	var c *bridge.Client
	var b *nfs3.DriveBackend
	var top []byte
	open := func() {
		t.Helper()
		c, err = bridge.OpenExclusive(ctx, connect, journal)
		must(err)
		b, top, err = nfs3.NewDriveBackend(ctx, c)
		must(err)
	}
	save := func(name string) {
		t.Helper()
		out, code := b.Do(ctx, nfs3.Request{Proc: 8, Handle: top, Name: name, Unchecked: true})
		if code != 0 {
			t.Fatal("create", name, code)
		}
		out, code = b.Do(ctx, nfs3.Request{Proc: 7, Handle: out.Handle, Data: []byte(name), Count: uint32(len(name))})
		if code != 0 || !out.Synced || !c.Held() {
			t.Fatal("write", name, code, out.Synced, c.Held())
		}
		if r := holdRequest(g, other, "", "GET", "/v1/stat?path=/"+name, ""); !strings.Contains(r.Body.String(), fmt.Sprintf(`"size":%d,`, len(name))) {
			t.Fatal("told that it is saved, but it is not", name, r.Body)
		}
	}
	refused := func(want int) {
		t.Helper()
		for _, who := range []string{token, other} {
			if got := holdRequest(g, who, "", "POST", "/v1/mutations", `{"id":"x","expectedRevision":99999,"ops":[]}`).Code; (got == 409) != (want == 409) {
				t.Fatal("ordinary writer", got)
			}
		}
	}
	open()
	save("first")
	refused(409)

	// Names and attributes come from memory for the next second.
	before := requests.Load()
	for _, name := range []string{"first", "absent", "._first"} {
		if _, code := b.Do(ctx, nfs3.Request{Proc: 3, Handle: top, Name: name}); (code == 0) != (name == "first") {
			t.Fatal("lookup", name, code)
		}
	}
	if n := requests.Load() - before; n != 0 {
		t.Fatal("lookups asked the server", n)
	}

	// Reading in order asks once for each MiB, whatever the kernel's order is.
	big := make([]byte, 3<<20+12345)
	for i := range big {
		big[i] = byte(i ^ i>>8 ^ i>>16)
	}
	made, code := b.Do(ctx, nfs3.Request{Proc: 8, Handle: top, Name: "big", Unchecked: true})
	for at := 0; at < len(big) && code == 0; at += 1 << 20 {
		part := big[at:min(at+1<<20, len(big))]
		_, code = b.Do(ctx, nfs3.Request{Proc: 7, Handle: made.Handle, Offset: uint64(at), Data: part, Count: uint32(len(part))})
	}
	if code != 0 {
		t.Fatal("big", code)
	}
	before = requests.Load()
	for i := 0; i < 50; i++ {
		at := (i ^ 1) << 16 // pairs arrive swapped
		out, code := b.Do(ctx, nfs3.Request{Proc: 6, Handle: made.Handle, Offset: uint64(at), Count: 1 << 16})
		if want := big[min(at, len(big)):min(at+1<<16, len(big))]; code != 0 || !bytes.Equal(out.Data, want) || out.EOF != (at+1<<16 >= len(big)) {
			t.Fatal("read", at, code, len(out.Data), out.EOF)
		}
	}
	if n := requests.Load() - before; n > 8 {
		t.Fatal("requests for 3 MiB", n)
	}

	// An outage, then a change that arrives while its answer does not.
	away.Store(true)
	time.AfterFunc(700*time.Millisecond, func() { away.Store(false) })
	save("outage")
	deaf.Store("/v1/mutations")
	save("deaf")

	// The same for changes that must happen once and only once.
	for _, lost := range []bool{true, false} {
		for _, r := range []nfs3.Request{
			{Proc: 9, Name: "folder"}, {Proc: 14, Name: "folder", Other: top, NewName: "moved"}, {Proc: 13, Name: "moved"},
			{Proc: 10, Name: "link", Target: "first"}, {Proc: 12, Name: "link"},
		} {
			if lost {
				deaf.Store("/v1/mutations")
			} else {
				away.Store(true)
				time.AfterFunc(300*time.Millisecond, func() { away.Store(false) })
			}
			was := store.Status().Revision
			r.Handle = top
			if _, code := b.Do(ctx, r); code != 0 || store.Status().Revision != was+1 {
				t.Fatal("lost", lost, "procedure", r.Proc, "status", code, "changes", store.Status().Revision-was)
			}
		}
	}

	// A helper that died: another one continues, a stranger does not.
	must(c.Close())
	refused(409)
	open()
	save("continued")
	if _, err := bridge.OpenExclusive(ctx, func() (*bridge.Client, error) { return bridge.New(api.URL, cfg.Workspace, other) }, filepath.Join(dir, "other")); err == nil {
		t.Fatal("second writer")
	}

	// The release arrives, its answer does not.
	deaf.Store("/v1/release")
	if c.ReleaseDurableHold(ctx, journal) == nil {
		t.Fatal("lost answer")
	}
	must(c.Close())
	open()
	save("again")
	must(c.ReleaseDurableHold(ctx, journal))
	must(c.Close())
	refused(400)

	// While away, somebody else became the writer.
	late, err := bridge.OpenExclusive(ctx, func() (*bridge.Client, error) { return bridge.New(api.URL, cfg.Workspace, other) }, filepath.Join(dir, "other"))
	must(err)
	defer late.Close()
	if _, err := bridge.OpenExclusive(ctx, connect, journal); err == nil {
		t.Fatal("took the drive from its writer")
	}
}
