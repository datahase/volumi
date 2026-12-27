package nfs3

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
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

// The NFS exchange is entirely in memory. The HTTP side uses an isolated,
// numeric loopback test server, with the real store and bridge journal.
// older answers like a server from before the promise that a receipt is synced.
type older struct{ http.ResponseWriter }

func (w older) Write(b []byte) (int, error) {
	w.Header().Del(drive.SyncedHeader)
	return w.ResponseWriter.Write(b)
}

func TestWireToDrive(t *testing.T) {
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
	store, err := drive.Open(filepath.Join(dir, "drive"), 32<<20)
	must(err)
	defer store.Close()
	var lostReceipt, failSync, losePostStat atomic.Bool
	var committed, rejectSpace atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic" || r.Header.Get("X-Volumi-Workspace") != "test" {
			w.WriteHeader(401)
			return
		}
		if rejectSpace.Load() && r.Method == "POST" && r.URL.Path == "/v1/mutations" {
			w.WriteHeader(http.StatusInsufficientStorage)
			io.WriteString(w, `{"error":"ENOSPC"}`)
			return
		}
		if lostReceipt.Load() && strings.HasPrefix(r.URL.Path, "/v1/mutations") {
			if r.Method == "POST" {
				store.ServeHTTP(httptest.NewRecorder(), r)
			}
			w.WriteHeader(503)
			return
		}
		if failSync.Load() && r.URL.Path == "/v1/stable" {
			w.WriteHeader(503)
			return
		}
		if losePostStat.Load() && committed.Load() && r.URL.Path == "/v1/stat" {
			w.WriteHeader(503)
			return
		}
		store.ServeHTTP(older{w}, r)
		if losePostStat.Load() && r.Method == "POST" {
			committed.Store(true)
		}
	}))
	defer api.Close()
	client, err := bridge.New(api.URL, "test", "synthetic")
	must(err)
	must(client.Open(ctx, filepath.Join(dir, "journal"), false))
	defer client.Close()
	backend, root, err := NewDriveBackend(ctx, client)
	must(err)
	service := Service{Backend: backend, UID: 501, GID: 20, Verifier: [8]byte{42}}
	export := "/" + strings.Repeat("a", 64)
	rpc, err := NewRPC(export, 501, root, service.Call)
	must(err)
	conn, peer := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- rpc.Serve(ctx, peer) }()
	defer conn.Close()
	must(conn.SetDeadline(time.Now().Add(25 * time.Second)))
	words := func(numbers ...uint32) []byte {
		var b []byte
		for _, n := range numbers {
			b = binary.BigEndian.AppendUint32(b, n)
		}
		return b
	}
	opaque := func(s string) []byte {
		b := append(words(uint32(len(s))), s...)
		for len(b)%4 != 0 {
			b = append(b, 0)
		}
		return b
	}
	call := func(xid, program, proc, status uint32, parts ...[]byte) []byte {
		t.Helper()
		b := words(xid, 0, 2, program, 3, proc, 1, 20, 123, 0, 501, 20, 0, 0, 0)
		for _, part := range parts {
			b = append(b, part...)
		}
		_, err := conn.Write(append(words(uint32(len(b))|0x80000000), b...))
		must(err)
		var size uint32
		must(binary.Read(conn, binary.BigEndian, &size))
		if size < 0x8000001c || size > 0x80200000 {
			t.Fatalf("record size %x", size)
		}
		reply := make([]byte, size&0x7fffffff)
		_, err = io.ReadFull(conn, reply)
		must(err)
		if !bytes.HasPrefix(reply, words(xid, 1, 0, 0, 0, 0, status)) {
			t.Fatalf("proc %d xid %d got %x", proc, xid, reply[:28])
		}
		return reply[28:]
	}
	rootFH := opaque(string(root))
	if !bytes.Equal(call(1, 100005, 1, 0, opaque(export)), append(rootFH, words(1, 1)...)) {
		t.Fatal("MOUNT handle")
	}
	const nfs = 100003
	attr := func(mode uint32) []byte { return words(1, mode, 0, 0, 0, 0, 0) }
	file := call(2, nfs, 8, 0, rootFH, opaque("main.js"), words(1), attr(0600))
	if !bytes.HasPrefix(file, words(1, 32)) || len(file) < 40 {
		t.Fatal("file handle")
	}
	fh := file[4:40]
	payload := "module.exports = 42\n"
	write := func(xid, stable, status uint32) []byte {
		return call(xid, nfs, 7, status, fh, words(0, 0, uint32(len(payload)), stable), opaque(payload))
	}
	a := write(3, 0, 0)
	if !bytes.Equal(a, write(3, 0, 0)) || !bytes.HasSuffix(a, append(words(uint32(len(payload)), 0), service.Verifier[:]...)) {
		t.Fatal("duplicate or stability")
	}
	write(4, 2, 10004)
	call(5, nfs, 21, 10004, fh, words(0, 0, 0))
	if store.Status().Revision != 2 {
		t.Fatal("duplicate/unsupported mutation advanced revision")
	}
	call(6, nfs, 15, 0, fh, rootFH, opaque("hard"))
	link := call(7, nfs, 10, 0, rootFH, opaque("soft"), attr(0777), opaque("main.js"))
	if len(link) < 40 || !bytes.HasSuffix(call(8, nfs, 5, 0, link[4:40]), opaque("main.js")) {
		t.Fatal("symlink")
	}
	call(9, nfs, 2, 0, fh, attr(0700), words(0))
	alias := call(10, nfs, 3, 0, rootFH, opaque("hard"))
	if !bytes.HasPrefix(alias, fh) {
		t.Fatal("alias handle changed")
	}
	call(11, nfs, 14, 0, rootFH, opaque("hard"), rootFH, opaque("renamed"))
	got := call(12, nfs, 6, 0, fh, words(0, 0, 512))
	if !bytes.HasSuffix(got, append(words(uint32(len(payload)), 1), opaque(payload)...)) {
		t.Fatal("read/EOF")
	}
	for _, p := range []string{"/main.js", "/renamed"} {
		e, err := client.Stat(ctx, p)
		must(err)
		if e.Mode != 0700 || e.Links != 2 || e.Size != int64(len(payload)) {
			t.Fatal(e)
		}
		b, err := client.Read(ctx, e, 0, len(payload))
		must(err)
		if string(b) != payload {
			t.Fatal("direct mismatch")
		}
	}
	e, err := client.Stat(ctx, "/soft")
	must(err)
	if e.Target != "main.js" || e.Kind != "symlink" {
		t.Fatal("link metadata")
	}
	call(13, nfs, 1, 70, opaque(strings.Repeat("x", 32)))
	if store.Status().Revision != 6 {
		t.Fatal("unexpected revision")
	}
	for _, bad := range []string{"/tmp/escape", "../outside", "foo/../../bar", strings.Repeat("a", 1025)} {
		if safeLink(bad) {
			t.Fatal("unsafe symlink accepted")
		}
	}
	must(client.Apply(ctx, 6, drive.Operation{Kind: "symlink", Path: "/bad", Target: "../outside"}))
	bad := call(14, nfs, 3, 0, rootFH, opaque("bad"))
	call(15, nfs, 5, 13, bad[:36])
	losePostStat.Store(true)
	withoutAttrs := call(16, nfs, 8, 0, rootFH, opaque("delivered"), words(1), attr(0600))
	if !bytes.Equal(withoutAttrs, words(0, 0, 0, 0)) || store.Status().Revision != 8 {
		t.Fatal("failed post-stat changed commit outcome")
	}
	losePostStat.Store(false)
	call(17, nfs, 3, 0, rootFH, opaque("delivered"))
	serviceStable := &Service{Backend: backend, UID: 501, GID: 20, Stable: true, Verifier: [8]byte{12}}
	args := func(stable uint32) []byte {
		return bytes.Join([][]byte{fh, words(0, 0, 3, stable), opaque("new")}, nil)
	}
	commit := func(count uint32) []byte {
		return serviceStable.Call(ctx, 21, append(bytes.Clone(fh), words(0, 0, count)...))
	}
	for _, stability := range []uint32{1, 2} {
		reply := serviceStable.Call(ctx, 7, args(stability))
		if !bytes.HasSuffix(reply, append(words(3, 2), serviceStable.Verifier[:]...)) {
			t.Fatalf("not stable: %x", reply)
		}
		for _, n := range []uint32{0, 1, 0xffffffff} {
			reply = commit(n)
			if !bytes.HasPrefix(reply, words(0)) || !bytes.HasSuffix(reply, serviceStable.Verifier[:]) {
				t.Fatal("COMMIT", n)
			}
		}
	}
	defer func(wait time.Duration) { outageWait = wait }(outageWait)
	outageWait = 0
	failSync.Store(true)
	exact3(t, serviceStable.Call(ctx, 7, args(2)), words(jukebox, 0, 0))
	exact3(t, commit(0), words(jukebox, 0, 0))
	exact3(t, serviceStable.Call(ctx, 7, args(0)), words(jukebox, 0, 0))
	if store.Status().Revision != 11 {
		t.Fatal("unstable fence failed")
	}
	failSync.Store(false)
	if !bytes.HasSuffix(commit(0), serviceStable.Verifier[:]) {
		t.Fatal("barrier retry")
	}
	current, err := client.Stat(ctx, "/main.js")
	must(err)
	actual, err := client.Read(ctx, current, 0, int(current.Size))
	must(err)
	if string(actual) != "new"+payload[3:] {
		t.Fatal("bytes after failed barrier")
	}
	failSync.Store(true)
	exact3(t, commit(1), words(5, 0, 0))
	exact3(t, serviceStable.Call(ctx, 7, args(2)), words(5, 0, 0))
	if store.Status().Revision != 11 {
		t.Fatal("failed COMMIT allowed mutation")
	}
	failSync.Store(false)
	if !bytes.HasSuffix(commit(0), serviceStable.Verifier[:]) {
		t.Fatal("commit retry")
	}
	lostReceipt.Store(true)
	exact3(t, serviceStable.Call(ctx, 7, args(2)), words(jukebox, 0, 0))
	exact3(t, commit(0), words(jukebox, 0, 0))
	if state, err := client.VerifiedState(); err != nil || state != "pending" {
		t.Fatal(state, err)
	}
	lostReceipt.Store(false)
	if !bytes.HasSuffix(commit(1), serviceStable.Verifier[:]) || store.Status().Revision != 12 {
		t.Fatal("late receipt duplicated or lost")
	}
	if state, err := client.VerifiedState(); err != nil || state != "idle" {
		t.Fatal(state, err)
	}
	create := func(v uint32) []byte {
		return serviceStable.Call(ctx, 8, bytes.Join([][]byte{rootFH, opaque("exclusive"), words(2, 123, v)}, nil))
	}
	first := create(7)
	if len(first) < 44 || !bytes.HasPrefix(first, words(0, 1, 32)) || !bytes.HasPrefix(create(7), first[:44]) || !bytes.HasPrefix(create(8), words(17)) || store.Status().Revision != 13 {
		t.Fatal("exclusive create replay")
	}
	stableCall := func(proc, want uint32, parts ...[]byte) []byte {
		t.Helper()
		resp := serviceStable.Call(ctx, proc, bytes.Join(parts, nil))
		if !bytes.HasPrefix(resp, words(want)) {
			t.Fatalf("procedure %d expected %d got %x", proc, want, resp)
		}
		return resp[4:]
	}
	unchecked := func(name string, attrs []byte) []byte {
		t.Helper()
		reply := stableCall(8, 0, rootFH, opaque(name), words(0), attrs)
		if len(reply) < 40 || !bytes.HasPrefix(reply, words(1, 32)) {
			t.Fatalf("create %s: %x", name, reply)
		}
		return reply[4:40]
	}
	truncate := words(1, 0600, 0, 0, 1, 0, 0, 0, 0)
	checkFile := func(name string, mode uint32, want string) {
		t.Helper()
		e, err := client.Stat(ctx, "/"+name)
		must(err)
		if e.Size != int64(len(want)) || e.Mode != mode {
			t.Fatal(e)
		}
		if len(want) > 0 {
			data, err := client.Read(ctx, e, 0, len(want))
			must(err)
			if string(data) != want {
				t.Fatalf("%s got %q", name, data)
			}
		}
	}
	ordinary := unchecked("ordinary", truncate)
	stableCall(7, 0, ordinary, words(0, 0, 3, 2), opaque("abc"))
	rev := store.Status().Revision
	rejectSpace.Store(true)
	stableCall(7, 28, ordinary, words(0, 0, 3, 2), opaque("bad"))
	rejectSpace.Store(false)
	checkFile("ordinary", 0600, "abc")
	stableCall(9, 0, rootFH, opaque("nested"), attr(0700))
	dirHandle := stableCall(3, 0, rootFH, opaque("nested"))[:36]
	stableCall(8, 0, dirHandle, opaque("child"), words(0), attr(0600))
	stableCall(13, 66, rootFH, opaque("nested"))
	stableCall(3, 0, dirHandle, opaque("child"))
	if store.Status().Revision != rev+2 {
		t.Fatal("rejected RPC mutated store")
	}
	rev = store.Status().Revision
	if !bytes.Equal(unchecked("ordinary", attr(0400)), ordinary) || store.Status().Revision != rev {
		t.Fatal("unchecked reopen changed identity or revision")
	}
	checkFile("ordinary", 0600, "abc")
	if !bytes.Equal(unchecked("ordinary", truncate), ordinary) {
		t.Fatal("truncate replaced inode")
	}
	checkFile("ordinary", 0600, "")

	// One SETATTR changes size, mode and mtime at one revision.
	rev = store.Status().Revision
	stableCall(2, 0, ordinary, words(1, 0400, 0, 0, 1, 0, 3, 0, 2, 1700000000, 123, 0))
	checkFile("ordinary", 0400, "\x00\x00\x00")
	changed, err := client.Stat(ctx, "/ordinary")
	must(err)
	if changed.ChangedNs <= 0 || changed.ModifiedNs != 1700000000000000123 || changed.ChangedNs == changed.ModifiedNs || store.Status().Revision != rev+1 {
		t.Fatal(changed)
	}
	stableCall(2, 13, ordinary, words(1, 0600, 0, 0, 1, 0, 1, 0, 0, 0))
	checkFile("ordinary", 0400, "\x00\x00\x00")
	// Darwin can send CREATE EXCLUSIVE, SETATTR 0400, then WRITE.
	gitObject := first[8:44]
	stableCall(2, 0, gitObject, attr(0400), words(0))
	stableCall(7, 13, gitObject, words(0, 1, 1, 2), opaque("X"))
	stableCall(7, 0, gitObject, words(0, 0, 3, 2), opaque("git"))
	rev = store.Status().Revision
	stableCall(7, 13, gitObject, words(0, 0, 3, 2), opaque("bad"))
	stableCall(8, 13, rootFH, opaque("exclusive"), words(0), truncate)
	if store.Status().Revision != rev {
		t.Fatal("rejected write mutated file")
	}
	checkFile("exclusive", 0400, "git")

	for _, name := range []string{"reopen", "commit", "rename", "link", "remove"} {
		h := unchecked(name, attr(0400))
		id := backend.handles[string(h[4:])]
		if backend.initial[id] == 0 {
			t.Fatal("missing grant", name)
		}
		want := uint32(13)
		switch name {
		case "reopen":
			unchecked(name, attr(0400))
		case "commit":
			stableCall(21, 0, h, words(0, 0, 0))
		case "rename":
			stableCall(14, 0, rootFH, opaque(name), rootFH, opaque("moved"))
			name = "moved"
		case "link":
			stableCall(15, 0, h, rootFH, opaque("alias"))
			stableCall(12, 0, rootFH, opaque("alias"))
		case "remove":
			stableCall(12, 0, rootFH, opaque(name))
			want = 70
		}
		if _, ok := backend.initial[id]; ok {
			t.Fatal("retained grant", name)
		}
		rev = store.Status().Revision
		stableCall(7, want, h, words(0, 0, 1, 2), opaque("X"))
		if store.Status().Revision != rev {
			t.Fatal("revoked write mutated file", name)
		}
		if want == 13 {
			checkFile(name, 0400, "")
		}
	}
	must(conn.Close())
	must(<-done)
}
