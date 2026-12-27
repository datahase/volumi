package nfs3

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

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// Model the serialized CREATE, SETATTR, WRITE, COMMIT and reread pattern
// in the real Darwin trace. Require actual publications and actual barriers.
// The synthetic HTTP wrapper only supplies a hold for this one client.
func TestHeldSerialPublication(t *testing.T) {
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
	store, err := drive.CreateJournal(filepath.Join(dir, "store"), 16<<20)
	must(err)
	defer store.Close()
	var posts, barriers, reads, inspects atomic.Int64
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Get("X-Volumi-Hold")) != 64 {
			t.Error("hold missing")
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
		case "/v1/mutations":
			posts.Add(1)
		case "/v1/stable":
			barriers.Add(1)
		case "/v1/read", "/v1/current":
			reads.Add(1)
		case "/v1/inspect", "/v1/lookup", "/v1/stat":
			inspects.Add(1)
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
	b, root, err := NewDriveBackend(ctx, c)
	must(err)
	svc := Service{Backend: b, Stable: true, Verifier: [8]byte{4}}
	rpc, err := NewRPC(rpcExport, 501, root, svc.Call)
	must(err)
	rpc.EnableSmallFiles(b, &svc)
	inspects.Store(0)
	call := func(q Request) Result {
		t.Helper()
		out, code := b.Do(ctx, q)
		if code != 0 {
			t.Fatalf("proc=%d status=%d", q.Proc, code)
		}
		return out
	}
	const count = 24
	var handles [][]byte
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("file-%d", i)
		file := call(Request{Proc: 8, Handle: root, Name: name})
		payload := bytes.Repeat([]byte{byte(i)}, 1024)
		call(Request{Proc: 7, Handle: file.Handle, Data: payload, Count: 1024})
		payload[0] ^= 0xff
		if !call(Request{Proc: 21, Handle: file.Handle}).Synced {
			t.Fatal("missing sync")
		}
		ts := int64(i + 1)
		call(Request{Proc: 2, Handle: file.Handle, Mtime: &ts})
		handles = append(handles, file.Handle)
	}
	for i, h := range handles {
		f := call(Request{Proc: 3, Handle: root, Name: fmt.Sprintf("file-%d", i)})
		if !bytes.Equal(f.Handle, h) || f.Entry.ModifiedNs != int64(i+1) {
			t.Fatal("stale identity")
		}
		got := call(Request{Proc: 6, Handle: h, Count: 4096})
		if !bytes.Equal(got.Data, bytes.Repeat([]byte{byte(i)}, 1024)) || !got.EOF {
			t.Fatal("stale content")
		}
	}
	counters := b.CommitStats()
	if counters.VerifiedSmallWrites != count || counters.ReboundSmallWrites != count || counters.CarriedAttributes == 0 ||
		reads.Load() != 0 || inspects.Load() != 0 || barriers.Load() != count || posts.Load() != count*3 || store.Status().Revision != count*3 {
		t.Fatalf("counts %+v GETs %d inspections %d barriers %d posts %d", counters, reads.Load(), inspects.Load(), barriers.Load(), posts.Load())
	}
	stats := c.CacheStats()
	if stats.Entries != count || stats.CleanBytes != 1024*count {
		t.Fatalf("duplicated content %+v", stats)
	}
	// Invalid candidates cannot warm an unbound inode or move an existing key.
	first := handles[0]
	original := call(Request{Proc: 1, Handle: first}).Entry
	bad := original
	bad.Inode += 1000
	if c.RememberHeldContent(bad, bytes.Repeat([]byte("!"), 1024)) ||
		c.RememberHeldContent(bad, make([]byte, 1023)) {
		t.Fatal("admitted mismatched content")
	}
	bad.Version++
	if c.RebindHeldContent(original, bad) {
		t.Fatal("rekeyed different inode")
	}
	bad = original
	bad.Version++
	bad.Mode = 0200
	if c.RememberHeldContent(bad, make([]byte, 1024)) || c.RebindHeldContent(original, bad) {
		t.Fatal("admitted unreadable data")
	}
	bad.Mode = original.Mode
	bad.Hash = strings.Repeat("f", 64)
	if c.RebindHeldContent(original, bad) {
		t.Fatal("rekeyed different digest")
	}
	if _, ok := c.HeldRange(original, 0, 4096); !ok {
		t.Fatal("invalid candidate displaced current entry")
	}
	// A partial write changes the digest, so no older data can be carried.
	call(Request{Proc: 7, Handle: first, Offset: 512, Data: []byte("a"), Count: 1})
	changed := call(Request{Proc: 6, Handle: first, Count: 1025})
	want := make([]byte, 1024)
	want[512] = 'a'
	if !changed.EOF || !bytes.Equal(changed.Data, want) || reads.Load() != 1 {
		t.Fatal("partial write reused cached bytes")
	}
	// Every hard link must see the new contents after a single-name write.
	call(Request{Proc: 15, Handle: first, Other: root, Name: "alias"})
	call(Request{Proc: 3, Handle: root, Name: "file-0"})
	call(Request{Proc: 3, Handle: root, Name: "alias"})
	call(Request{Proc: 7, Handle: first, Data: []byte("z"), Count: 1})
	for _, name := range []string{"file-0", "alias"} {
		entry := call(Request{Proc: 3, Handle: root, Name: name})
		if entry.Entry.Version != store.Status().Revision || entry.Entry.Links != 2 {
			t.Fatal("stale hardlink", name)
		}
	}
	// Removing search permission on the parent invalidates every child.
	noSearch := uint32(0600)
	call(Request{Proc: 2, Handle: root, Mode: &noSearch})
	if _, code := b.Do(ctx, Request{Proc: 6, Handle: handles[1], Count: 1024}); code != 13 {
		t.Fatal("ancestor search denial bypassed", code)
	}
	must(c.ReleaseHold(ctx))
}
