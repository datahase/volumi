package nfs3

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net"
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

// heldStore admits one writer key and refuses every other, as the server does.
func heldStore(store *drive.Store, down *atomic.Bool) http.Handler {
	var key atomic.Value
	key.Store("")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k := r.Header.Get("X-Volumi-Hold")
		switch {
		case down.Load():
			w.WriteHeader(503)
		case r.URL.Path == "/v1/hold" && key.CompareAndSwap("", k):
			w.Write([]byte(`{"held":true,"revision":0}`))
		case k != "" && k != key.Load():
			w.WriteHeader(409)
		default:
			store.ServeHTTP(w, r)
		}
	})
}

func TestWorksetBackend(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := drive.CreateJournal(filepath.Join(parent, "store"), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var down atomic.Bool
	api := httptest.NewServer(heldStore(store, &down))
	defer api.Close()
	journal := filepath.Join(parent, "journal")
	open := func() (*bridge.WorkingSet, *WorksetBackend, []byte) {
		t.Helper()
		set, err := bridge.OpenWorkingSet(ctx, api.URL, "synthetic", strings.Repeat("ab", 32), journal)
		if err != nil {
			t.Fatal(err)
		}
		b, root, err := NewWorksetBackend(set)
		if err != nil {
			t.Fatal(err)
		}
		return set, b, root
	}
	set, b, root := open()
	do := func(want uint32, r Request) Result {
		t.Helper()
		r.Count = max(r.Count, uint32(len(r.Data)))
		out, code := b.Do(ctx, r)
		if code != want {
			t.Fatalf("proc %d %s status %d want %d", r.Proc, r.Name, code, want)
		}
		return out
	}
	local := func() uint64 { return set.Status().Local }

	verifier := []byte("12345678")
	f := do(0, Request{Proc: 8, Handle: root, Name: "a", Exclusive: verifier})
	if again := do(0, Request{Proc: 8, Handle: root, Name: "a", Exclusive: verifier}); !bytes.Equal(again.Handle, f.Handle) || local() != 1 {
		t.Fatal("exclusive retry was not idempotent")
	}
	do(17, Request{Proc: 8, Handle: root, Name: "a", Exclusive: []byte("87654321")})
	readonly, big := uint32(0444), uint64(bridge.MaxLocalFile+1)
	do(0, Request{Proc: 2, Handle: f.Handle, Mode: &readonly})
	down.Store(true)

	// UNSTABLE is visible but unjournaled. COMMIT is recoverable on this Mac
	// while the server has nothing.
	before := local()
	if out := do(0, Request{Proc: 7, Handle: f.Handle, Offset: 2, Data: []byte("xy")}); out.Synced || out.Entry.Size != 4 || local() != before {
		t.Fatal("unstable write claimed durability")
	}
	if out := do(0, Request{Proc: 6, Handle: f.Handle, Count: 9}); !bytes.Equal(out.Data, []byte("\x00\x00xy")) || !out.EOF {
		t.Fatal("read after write")
	}
	if out := do(0, Request{Proc: 21, Handle: f.Handle}); !out.Synced || local() != before+1 {
		t.Fatal("commit")
	}
	if out := do(0, Request{Proc: 7, Handle: f.Handle, Stability: 2, Data: []byte("0")}); !out.Synced || local() != before+2 {
		t.Fatal("file sync")
	}
	do(0, Request{Proc: 7, Handle: f.Handle, Offset: 4, Data: []byte("lost with the helper")})
	do(27, Request{Proc: 7, Handle: f.Handle, Offset: bridge.MaxLocalFile, Data: []byte("x")})
	do(27, Request{Proc: 2, Handle: f.Handle, Size: &big})
	if out := do(0, Request{Proc: 15, Handle: f.Handle, Other: root, Name: "link"}); out.Entry.Links != 2 || !bytes.Equal(out.Handle, f.Handle) {
		t.Fatal("hard link", out.Entry)
	}
	do(17, Request{Proc: 15, Handle: f.Handle, Other: root, Name: "link"})
	do(0, Request{Proc: 12, Handle: root, Name: "link"})
	do(22, Request{Proc: 3, Handle: root, Name: ".."})
	do(2, Request{Proc: 3, Handle: root, Name: "none"})
	forged := bytes.Clone(f.Handle)
	forged[31] ^= 1
	do(70, Request{Proc: 1, Handle: forged})

	// Leave without Drain, as a killed helper would.
	// The worker learns that the server is gone from its next failed send.
	for end := time.Now().Add(5 * time.Second); set.Status().State() != "offline" && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	if s := set.Status(); s.Verified > 2 || s.State() != "offline" {
		t.Fatal(s)
	}
	if err := set.Close(); err != nil {
		t.Fatal(err)
	}
	down.Store(false)
	old := f.Handle
	set, b, root = open()
	do(70, Request{Proc: 1, Handle: old}) // capabilities end with the mount
	f = do(0, Request{Proc: 3, Handle: root, Name: "a"})
	if out := do(0, Request{Proc: 6, Handle: f.Handle, Count: 99}); !bytes.Equal(out.Data, []byte("0\x00xy")) || out.Entry.Mode != 0444 {
		t.Fatalf("%q", out.Data)
	}

	// Editor save. The handle follows its file, and the replaced one goes stale.
	mode := uint32(0755)
	dir := do(0, Request{Proc: 9, Handle: root, Name: "src", Mode: &mode})
	tmp := do(0, Request{Proc: 8, Handle: dir.Handle, Name: "tmp", Unchecked: true})
	do(0, Request{Proc: 7, Handle: tmp.Handle, Data: []byte("new")})
	do(0, Request{Proc: 14, Handle: dir.Handle, Name: "tmp", Other: root, NewName: "a"})
	do(70, Request{Proc: 1, Handle: f.Handle})
	if out := do(0, Request{Proc: 21, Handle: tmp.Handle}); out.Entry.Path != "/a" || out.Entry.Size != 3 {
		t.Fatal(out.Entry)
	}
	do(0, Request{Proc: 10, Handle: dir.Handle, Name: "ln", Target: "../a"})
	do(66, Request{Proc: 13, Handle: root, Name: "src"})
	do(21, Request{Proc: 12, Handle: root, Name: "src"})
	if out := do(0, Request{Proc: 16, Handle: root}); len(out.Entries) != 2 || out.Entries[0].Path != "/a" {
		t.Fatal(out.Entries)
	}

	if err := set.WaitVerified(ctx, local()); err != nil {
		t.Fatal(err)
	}

	// A full journal asks the client to retry and keeps every accepted write.
	down.Store(true)
	accepted := 0
	page := make([]byte, bridge.MaxLocalSave)
	for ; accepted < 1000; accepted++ {
		page[0] = byte(accepted + 1)
		if _, code := b.Do(ctx, Request{Proc: 7, Handle: tmp.Handle, Stability: 2, Count: uint32(len(page)), Data: page}); code == jukebox {
			break
		} else if code != 0 {
			t.Fatal(code)
		}
	}
	if s := set.Status(); accepted < 40 || accepted == 1000 || s.Pending != accepted || s.JournalBytes < 200<<20 {
		t.Fatal(accepted, s)
	}
	down.Store(false)
	if err := set.Reconnect(ctx); err != nil {
		t.Fatal(err)
	}
	for { // as the kernel does while the backlog drains
		if out, code := b.Do(ctx, Request{Proc: 21, Handle: tmp.Handle}); code != jukebox {
			if code != 0 || !out.Synced {
				t.Fatal("refused write was lost instead of retained")
			}
			break
		}
	}
	if err := set.WaitVerified(ctx, local()); err != nil {
		t.Fatal(err)
	}
	reader, err := bridge.New(api.URL, "synthetic", strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	e, err := reader.Stat(ctx, "/a")
	if err != nil {
		t.Fatal(err)
	}
	data, err := reader.Read(ctx, e, 0, 2)
	if err != nil || e.Size != bridge.MaxLocalSave || !bytes.Equal(data, []byte{byte(accepted + 1), 0}) {
		t.Fatal(data, err)
	}
	if err := set.Close(); err != nil {
		t.Fatal(err)
	}
}

// deferredFixture serves one mounted RPC session over a real loopback socket.
func deferredFixture(t *testing.T) (context.Context, *bridge.WorkingSet, *RPC, net.Conn, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(parent, 0700)
	store, err := drive.CreateJournal(filepath.Join(parent, "store"), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(heldStore(store, new(atomic.Bool)))
	set, err := bridge.OpenWorkingSet(ctx, api.URL, "synthetic", strings.Repeat("ab", 32), filepath.Join(parent, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	backend, root, err := NewWorksetBackend(set)
	if err != nil {
		t.Fatal(err)
	}
	service := Service{Backend: backend, UID: 501, Stable: true, Verifier: [8]byte{1}}
	rpc, err := NewRPC(rpcExport, 501, root, service.Call)
	if err != nil {
		t.Fatal(err)
	}
	rpc.EnableDeferredSync(backend)
	rpc.mounted = true
	client, server := net.Pipe()
	served := make(chan struct{})
	go func() { rpc.Serve(ctx, server); close(served) }()
	t.Cleanup(func() {
		client.Close()
		<-served
		set.Close()
		api.Close()
		store.Close()
		cancel()
	})
	return ctx, set, rpc, client, root
}
func createCall(xid uint32, root []byte, name string) []byte {
	var args writer3
	args.opaque(root)
	args.opaque([]byte(name))
	for _, v := range []uint32{1, 1, 0600, 0, 0, 0, 0, 0} { // guarded, mode only
		args.word(v)
	}
	return rpcCall(xid, rpcNFS, 8, 501, args)
}

func TestWorksetDeferredReplies(t *testing.T) {
	ctx, set, rpc, conn, root := deferredFixture(t)
	const n = 100
	go func() {
		for i := uint32(1); i <= n; i++ {
			call := createCall(i, root, fmt.Sprintf("f%d", i))
			conn.Write(append(rpcWords(uint32(len(call))|1<<31), call...))
		}
	}()
	seen := map[uint32]bool{}
	for len(seen) < n {
		reply, err := rpcRead(conn)
		if err != nil {
			t.Fatal(err)
		}
		if status := binary.BigEndian.Uint32(reply[24:]); status != 0 {
			t.Fatal("status", status)
		}
		seen[binary.BigEndian.Uint32(reply)] = true
		if uint64(len(seen)) > set.Status().Local {
			t.Fatal("a reply left before its change was durable")
		}
	}
	if set.Staged() != n || len(rpc.seen) != n {
		t.Fatal(set.Staged(), len(rpc.seen))
	}
	// An exact retry returns the original receipt and changes nothing.
	if again := rpc.answer(ctx, createCall(7, root, "f7")); binary.BigEndian.Uint32(again[24:]) != 0 || set.Staged() != n {
		t.Fatal("replay")
	}
	rpc.retained = rpcBudget
	if rpc.room() || len(rpc.seen) != n {
		t.Fatal("dropped a receipt that may be asked for")
	}
}

// Listing pages stay valid while the directory changes between them.
func TestWorksetDirectoryPages(t *testing.T) {
	ctx, set, rpc, _, root := deferredFixture(t)
	for i := 0; i < 60; i++ {
		if _, err := set.StageSave(bridge.LocalEdit{Path: fmt.Sprintf("/file-%02d", i), Create: true}); err != nil {
			t.Fatal(err)
		}
	}
	names := map[string]int{}
	var cookie uint64
	verifier := make([]byte, 8)
	for page := 0; ; page++ {
		var args writer3
		args.opaque(root)
		args.hyper(cookie)
		args = append(args, verifier...)
		args.word(1024)
		r := reader3{b: rpc.call(ctx, 16, args)}
		if status := r.word(); status != 0 {
			t.Fatal("status", status)
		}
		if r.boolean() {
			r.take(84)
		}
		verifier = bytes.Clone(r.take(8))
		for r.boolean() {
			r.hyper()
			name := string(r.opaque(255))
			cookie = r.hyper()
			names[name]++
		}
		if r.boolean() {
			break
		}
		if page == 0 { // removed, added and rewritten between two pages
			data := []byte("x")
			_, a := set.StageChange(drive.Operation{Kind: "unlink", Path: "/file-59"})
			_, b := set.StageSave(bridge.LocalEdit{Path: "/new", Create: true})
			_, c := set.StageSave(bridge.LocalEdit{Path: "/file-30", Data: data})
			if a != nil || b != nil || c != nil {
				t.Fatal(a, b, c)
			}
		}
	}
	for i := 0; i < 59; i++ {
		if names[fmt.Sprintf("file-%02d", i)] != 1 {
			t.Fatal("lost or repeated", i, names)
		}
	}
	if names["file-59"] != 0 || names["new"] != 1 {
		t.Fatal(names)
	}
}

// Buffered writes patch the resident copy. Freeing that copy first would make
// every later flush of the file, and of any file behind it, ask for a retry
// that can never succeed.
func TestWorksetKeepsBufferedBase(t *testing.T) {
	if testing.Short() {
		t.Skip("moves 150 MiB, too slow with the race detector")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := drive.CreateJournal(filepath.Join(parent, "store"), 256<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	api := httptest.NewServer(heldStore(store, new(atomic.Bool)))
	defer api.Close()
	set, err := bridge.OpenWorkingSet(ctx, api.URL, "synthetic", strings.Repeat("ab", 32), filepath.Join(parent, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	defer set.Close()
	b, root, err := NewWorksetBackend(set)
	if err != nil {
		t.Fatal(err)
	}
	do := func(r Request) (Result, uint32) {
		r.Count = uint32(len(r.Data))
		return b.Do(ctx, r)
	}
	must := func(r Request) Result {
		t.Helper()
		out, code := do(r)
		for code == jukebox && ctx.Err() == nil {
			out, code = do(r)
		}
		if code != 0 {
			t.Fatal(r.Proc, r.Name, code, set.Status())
		}
		return out
	}
	var small [40][]byte
	for i := range small {
		small[i] = must(Request{Proc: 8, Handle: root, Name: fmt.Sprintf("small%d", i)}).Handle
		must(Request{Proc: 7, Handle: small[i], Stability: 2, Data: bytes.Repeat([]byte("a"), 4096)})
	}
	if err := set.WaitVerified(ctx, set.Staged()); err != nil {
		t.Fatal(err)
	}
	for _, h := range small {
		must(Request{Proc: 7, Handle: h, Offset: 10, Data: []byte("patched")})
	}
	big := make([]byte, 30<<20)
	for i := range 5 {
		h := must(Request{Proc: 8, Handle: root, Name: fmt.Sprintf("big%d", i)}).Handle
		must(Request{Proc: 7, Handle: h, Stability: 2, Data: big})
	}
	for i, h := range small {
		if _, code := do(Request{Proc: 21, Handle: h}); code != 0 {
			t.Fatalf("commit of small%d: status %d", i, code)
		}
	}
	if err := set.WaitVerified(ctx, set.Staged()); err != nil {
		t.Fatal(err)
	}
	want := append(append(bytes.Repeat([]byte("a"), 10), "patched"...), bytes.Repeat([]byte("a"), 4096-17)...)
	for i, h := range small { // the publisher compared the server's hashes
		if out, code := b.Do(ctx, Request{Proc: 6, Handle: h, Count: 8192}); code != 0 || !bytes.Equal(out.Data, want) {
			t.Fatal("content", i, code)
		}
	}
}
