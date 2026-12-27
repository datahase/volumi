package nfs3

import (
	"bytes"
	"context"
	"encoding/binary"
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

// A read that needs a missing server ends with an error, not never. Writes and
// what is on this Mac go on, and the same read works once the server is back.
func TestWorksetReadWhileAway(t *testing.T) {
	defer func(d time.Duration) { patience = d }(patience)
	patience = 300 * time.Millisecond
	ctx := context.Background()
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	os.Chmod(dir, 0700)
	store, err := drive.CreateJournal(filepath.Join(dir, "store"), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var down atomic.Bool
	api := httptest.NewServer(heldStore(store, &down))
	defer api.Close()
	var set *bridge.WorkingSet
	b := NewDetachedBackend([32]byte{1})
	do := func(want uint32, r Request) Result {
		t.Helper()
		r.Count = max(r.Count, uint32(len(r.Data)))
		out, code := b.Do(ctx, r)
		if code != want {
			t.Fatalf("proc %d status %d want %d", r.Proc, code, want)
		}
		return out
	}
	open := func() {
		t.Helper()
		if set, err = bridge.OpenWorkingSet(ctx, api.URL, "synthetic", strings.Repeat("ab", 32), filepath.Join(dir, "journal")); err != nil {
			t.Fatal(err)
		}
		b.Attach(set)
	}
	open()
	f := do(0, Request{Proc: 8, Handle: b.Root(), Name: "f", Unchecked: true})
	do(0, Request{Proc: 7, Handle: f.Handle, Data: []byte("on the server"), Stability: 2})
	if err := set.WaitVerified(ctx, set.Status().Local); err != nil {
		t.Fatal(err)
	}
	set.Close()

	b = NewDetachedBackend([32]byte{1}) // the next helper has no bytes yet
	read := Request{Proc: 6, Handle: f.Handle, Count: 99}
	do(jukebox, read)
	time.Sleep(patience)
	do(5, read) // it cannot even open its files
	do(jukebox, Request{Proc: 7, Handle: f.Handle, Data: []byte("x")})
	open()
	defer func() { set.Close() }()
	down.Store(true)
	do(jukebox, read)
	time.Sleep(patience)
	do(5, read)
	g := do(0, Request{Proc: 8, Handle: b.Root(), Name: "g", Unchecked: true})
	do(0, Request{Proc: 7, Handle: g.Handle, Data: []byte("here"), Stability: 2})
	do(0, Request{Proc: 6, Handle: g.Handle, Count: 99})
	down.Store(false)
	if err := set.Reconnect(ctx); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if _, code := b.Do(ctx, read); code != jukebox {
			break // the fetch goes on between the calls
		}
	}
	if out := do(0, read); string(out.Data) != "on the server" {
		t.Fatalf("%q", out.Data)
	}
}

// A slow upload must not hold up the mount. macOS gives a call about half a
// minute, then the program sees an error. The fetch that a read or a partial
// write needs goes on by itself, and the client asks again.
func TestWorksetSlowServer(t *testing.T) {
	ctx := context.Background()
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	os.Chmod(dir, 0700)
	store, err := drive.CreateJournal(filepath.Join(dir, "store"), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var slow, uploading atomic.Bool
	held := heldStore(store, new(atomic.Bool))
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slow.Load() && r.Method == "POST" {
			uploading.Store(true)
			time.Sleep(4 * time.Second)
		}
		held.ServeHTTP(w, r)
	}))
	defer api.Close()
	open := func() (*bridge.WorkingSet, *WorksetBackend) {
		set, err := bridge.OpenWorkingSet(ctx, api.URL, "synthetic", strings.Repeat("ab", 32), filepath.Join(dir, "journal"))
		if err != nil {
			t.Fatal(err)
		}
		b := NewDetachedBackend([32]byte{1})
		b.Attach(set)
		return set, b
	}
	set, b := open()
	body := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	do := func(r Request) (Result, uint32) {
		t.Helper()
		r.Count = max(r.Count, uint32(len(r.Data)))
		start := time.Now()
		out, code := b.Do(ctx, r)
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("proc %d took %v", r.Proc, took)
		}
		return out, code
	}
	var files [][]byte
	for _, name := range []string{"read", "write", "other"} {
		f, _ := do(Request{Proc: 8, Handle: b.Root(), Name: name, Unchecked: true})
		if _, code := do(Request{Proc: 7, Handle: f.Handle, Data: body, Stability: 2}); code != 0 {
			t.Fatal(code)
		}
		files = append(files, f.Handle)
	}
	if err := set.WaitVerified(ctx, set.Status().Local); err != nil {
		t.Fatal(err)
	}
	set.Close()
	set, b = open() // nothing is on this Mac now
	defer func() { set.Close() }()
	slow.Store(true)
	if _, code := do(Request{Proc: 8, Handle: b.Root(), Name: "new", Unchecked: true}); code != 0 {
		t.Fatal(code)
	}
	for !uploading.Load() {
		time.Sleep(time.Millisecond)
	}
	if _, code := do(Request{Proc: 7, Handle: files[1], Offset: 100, Data: []byte("changed"), Stability: 2}); code != 0 {
		t.Fatal("write ", code)
	}
	read := Request{Proc: 6, Handle: files[0], Count: uint32(len(body))}
	if _, code := do(read); code != jukebox {
		t.Fatal("read ", code)
	}
	slow.Store(false)
	want := bytes.Clone(body)
	copy(want[100:], "changed")
	for i, content := range [][]byte{body, want} {
		read.Handle = files[i]
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			out, code := do(read)
			if code == 0 {
				if !bytes.Equal(out.Data, content) {
					t.Fatal("content of ", i)
				}
				break
			}
			if code != jukebox || time.Now().After(end) {
				t.Fatal(i, code)
			}
		}
	}
}

// A read from the server must not hold up other calls, and the client must get
// the bytes as its answer instead of "come back in five seconds".
func TestWorksetColdReadOverlaps(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	os.Chmod(dir, 0700)
	store, err := drive.CreateJournal(filepath.Join(dir, "store"), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	reading, answer := make(chan struct{}, 9), make(chan struct{})
	held := heldStore(store, new(atomic.Bool))
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("data") == "1" {
			reading <- struct{}{}
			<-answer
		}
		held.ServeHTTP(w, r)
	}))
	defer api.Close()
	open := func() *bridge.WorkingSet {
		set, err := bridge.OpenWorkingSet(ctx, api.URL, "synthetic", strings.Repeat("ab", 32), filepath.Join(dir, "journal"))
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	set := open()
	for _, name := range []string{"/a", "/b"} {
		if _, err := set.Save(bridge.LocalEdit{Path: name, Create: true, Data: []byte("content of " + name)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := set.WaitVerified(ctx, set.Status().Local); err != nil {
		t.Fatal(err)
	}
	set.Close()
	set = open() // nothing is on this Mac now
	defer func() { set.Close() }()
	b, root, err := NewWorksetBackend(set)
	if err != nil {
		t.Fatal(err)
	}
	service := Service{Backend: b, UID: 501, Stable: true, Verifier: [8]byte{1}}
	rpc, err := NewRPC(rpcExport, 501, root, service.Call)
	if err != nil {
		t.Fatal(err)
	}
	rpc.EnableDeferredSync(b)
	rpc.mounted = true
	conn := rpcPipe(t, rpc)
	send := func(xid, proc uint32, args writer3) {
		call := rpcCall(xid, rpcNFS, proc, 501, args)
		conn.Write(append(rpcWords(uint32(len(call))|1<<31), call...))
	}
	for i, name := range []string{"/a", "/b"} {
		e, err := set.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		var args writer3
		args.opaque(b.handle(e.Inode))
		for _, v := range []uint32{0, 0, 4096} {
			args.word(v)
		}
		send(uint32(10+i), 6, args)
	}
	<-reading
	var args writer3
	args.opaque(root)
	send(20, 1, args)
	reply, err := rpcRead(conn)
	if err != nil || binary.BigEndian.Uint32(reply) != 20 {
		t.Fatalf("%x %v", reply, err)
	}
	close(answer)
	for range 2 {
		reply, err := rpcRead(conn)
		if err != nil || binary.BigEndian.Uint32(reply[24:]) != 0 {
			t.Fatalf("%x %v", reply, err)
		}
		if want := []byte("content of /" + map[uint32]string{10: "a", 11: "b"}[binary.BigEndian.Uint32(reply)]); !bytes.Contains(reply, want) {
			t.Fatalf("%q", reply)
		}
	}
}

// macOS sets the same mode and time again after each create. That must not
// cost a journal record, and a real change must.
func TestWorksetRepeatedAttributes(t *testing.T) {
	ctx, set, rpc, _, root := deferredFixture(t)
	b := rpc.set
	f, code := b.Do(ctx, Request{Proc: 8, Handle: root, Name: "f", Unchecked: true})
	if code != 0 {
		t.Fatal(code)
	}
	mode, other, size := f.Entry.Mode, uint32(0600), uint64(0)
	mtime, later := f.Entry.ModifiedNs, f.Entry.ModifiedNs+1
	for i, c := range []struct {
		r    Request
		cost uint64
	}{{Request{Mode: &mode}, 0}, {Request{Mode: &mode, Mtime: &mtime}, 0}, {Request{Mtime: &later}, 1}, {Request{Mode: &other}, 1}, {Request{Size: &size}, 1}} {
		before := set.Staged()
		c.r.Proc, c.r.Handle = 2, f.Handle
		if _, code := b.Do(ctx, c.r); code != 0 || set.Staged()-before != c.cost {
			t.Fatal(i, code, set.Staged()-before)
		}
	}
	// A time set after a write that still waits must win over that write, even
	// the time the file had before.
	was, code := b.Do(ctx, Request{Proc: 1, Handle: f.Handle})
	if code != 0 {
		t.Fatal(code)
	}
	later = was.Entry.ModifiedNs
	if _, code := b.Do(ctx, Request{Proc: 7, Handle: f.Handle, Data: []byte("x"), Count: 1}); code != 0 {
		t.Fatal(code)
	}
	if _, code := b.Do(ctx, Request{Proc: 2, Handle: f.Handle, Mtime: &later}); code != 0 {
		t.Fatal(code)
	}
	if _, code := b.Do(ctx, Request{Proc: 21, Handle: f.Handle}); code != 0 {
		t.Fatal(code)
	}
	if now, code := b.Do(ctx, Request{Proc: 1, Handle: f.Handle}); code != 0 || now.Entry.ModifiedNs != later {
		t.Fatal(code, now.Entry.ModifiedNs, later)
	}
}
