package nfs3

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// macOS reads a program as root to check its signature. Against a real drive:
// root gets nothing else, other accounts get nothing at all, and neither the
// public export path nor a guess leads to a handle.
func TestRootReadsOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(err)
	must(os.Chmod(dir, 0700))
	store, err := drive.CreateJournal(filepath.Join(dir, "store"), 8<<20)
	must(err)
	defer store.Close()
	api := httptest.NewServer(store)
	defer api.Close()
	c, err := bridge.New(api.URL, "workspace", "synthetic")
	must(err)
	defer c.Close()
	must(c.Open(ctx, filepath.Join(dir, "journal"), false))
	must(c.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/tool", Data: []byte("program"), Mode: 0755}))
	must(c.Apply(ctx, 1, drive.Operation{Kind: "create", Path: "/secret", Data: []byte("private"), Mode: 0200}))
	must(c.Apply(ctx, 2, drive.Operation{Kind: "symlink", Path: "/link", Target: "tool"}))
	b, root, err := NewDriveBackend(ctx, c)
	must(err)
	service := Service{Backend: b, UID: 501, GID: 20, Stable: true, Verifier: [8]byte{42}}
	handle := func(name string) []byte {
		out, code := b.Do(ctx, Request{Proc: 3, Handle: root, Name: name})
		if code != 0 {
			t.Fatal(name, code)
		}
		return out.Handle
	}
	tool, secret, link := handle("tool"), handle("secret"), handle("link")
	rpc, err := NewRPC(rpcExport, 501, root, service.Call)
	must(err)
	rpc.EnableDarwinSetup()
	rpc.EnableWriteBatching()
	rpc.EnableContiguousWrites(b)
	args := func(parts ...any) []byte {
		var w writer3
		for _, p := range parts {
			switch p := p.(type) {
			case int:
				w.word(uint32(p))
			case string:
				w.opaque([]byte(p))
			case []byte:
				w.opaque(p)
			}
		}
		return w
	}
	xid := uint32(0)
	call := func(c net.Conn, program, proc, uid uint32, body []byte) []byte {
		t.Helper()
		xid++
		_, err := c.Write(framed(rpcCall(xid, program, proc, uid, body)))
		must(err)
		reply, err := rpcRead(c)
		must(err)
		return reply
	}
	// denied says that the call was refused before it reached the drive.
	denied := func(reply []byte) bool { return bytes.Equal(reply[4:], rpcWords(1, 1, 1, 1)) }
	status := func(reply []byte) uint32 {
		if len(reply) < 28 || binary.BigEndian.Uint32(reply[8:]) != 0 {
			return 99999
		}
		return binary.BigEndian.Uint32(reply[24:])
	}
	kernel, intruder := rpcPipe(t, rpc), rpcPipe(t, rpc)

	// Before the mount: a right handle is worthless, and so is a wrong path.
	if !denied(call(intruder, rpcNFS, 1, 501, args(tool))) {
		t.Fatal("served before the mount")
	}
	guess := "/" + string(bytes.Repeat([]byte("b"), 64))
	if s := status(call(intruder, rpcMount, 1, 0, rpcString(guess))); s != 13 {
		t.Fatal("wrong export", s)
	}
	for _, uid := range []uint32{502, 1, 1<<32 - 2} {
		if !denied(call(intruder, rpcMount, 1, uid, rpcString(rpcExport))) {
			t.Fatal("mounted by uid", uid)
		}
	}
	if s := status(call(kernel, rpcMount, 1, 0, rpcString(rpcExport))); s != 0 {
		t.Fatal("mount", s)
	}
	// After it: any account sees the path in the mount table. It gives no handle.
	for _, uid := range []uint32{0, 501} {
		if r := call(intruder, rpcMount, 1, uid, rpcString(rpcExport)); status(r) != 13 || len(r) != 28 {
			t.Fatal("a second mount got a handle", uid, r)
		}
	}

	type try struct {
		proc uint32
		args []byte
	}
	none := []any{0, 0, 0, 0, 0, 0} // attributes left alone
	reads := []try{
		{1, args(tool)}, {3, args(root, "tool")}, {4, args(tool, 63)}, {5, args(link)}, {6, args(tool, 0, 0, 100)},
		{16, append(append(args(root), make([]byte, 16)...), args(4096)...)}, {18, args(root)}, {19, args(root)}, {20, args(tool)},
	}
	changes := []try{
		{7, args(tool, 0, 0, 3, 0, "bad")}, {7, args(tool, 0, 0, 3, 2, "bad")}, {21, args(tool, 0, 0, 0)},
		{2, args(tool, 1, 0700, 0, 0, 0, 0, 0, 0)},
		{8, append(args(root, "new"), args(append([]any{0}, none...)...)...)}, {9, append(args(root, "newdir"), args(none...)...)},
		{10, append(append(args(root, "newlink"), args(none...)...), args("tool")...)}, {15, args(tool, root, "hard")},
		{14, args(root, "hard", root, "moved")}, {12, args(root, "moved")}, {13, args(root, "newdir")}, {12, args(root, "tool")},
	}
	before := store.Status()
	for _, r := range reads {
		if s := status(call(intruder, rpcNFS, r.proc, 0, r.args)); s != 0 {
			t.Fatal("root cannot read, procedure", r.proc, s)
		}
		if !denied(call(intruder, rpcNFS, r.proc, 502, r.args)) {
			t.Fatal("another account read, procedure", r.proc)
		}
	}
	// Root is held to the owner's permission bits, and to issued handles.
	if s := status(call(intruder, rpcNFS, 6, 0, args(secret, 0, 0, 100))); s != 13 {
		t.Fatal("root read a file without read permission", s)
	}
	for i := range len(tool) {
		wrong := bytes.Clone(tool)
		wrong[i] ^= 1
		if s := status(call(intruder, rpcNFS, 6, 0, args(wrong, 0, 0, 100))); s != 70 && s != 10001 {
			t.Fatal("guessed handle", s)
		}
	}
	for proc := range uint32(24) { // whatever is not listed as a read, known or not
		for _, uid := range []uint32{0, 502} {
			listed := proc == 0 || uid == 0 && (proc == 17 || bytes.ContainsRune([]byte{1, 3, 4, 5, 6, 16, 18, 19, 20}, rune(proc)))
			if r := call(intruder, rpcNFS, proc, uid, nil); !listed && !denied(r) {
				t.Fatal("procedure", proc, "uid", uid, r)
			}
		}
	}
	for _, w := range changes {
		for _, uid := range []uint32{0, 502} {
			if !denied(call(intruder, rpcNFS, w.proc, uid, w.args)) {
				t.Fatal("procedure", w.proc, "changed the drive as", uid)
			}
		}
	}
	// Joined writes take another path through the server.
	var burst []byte
	for i := range 2 {
		xid++
		burst = append(burst, framed(rpcCall(xid, rpcNFS, 7, 0, args(tool, 0, i*4, 4, 0, "evil")))...)
	}
	_, err = intruder.Write(burst)
	must(err)
	for range 2 {
		reply, err := rpcRead(intruder)
		must(err)
		if !denied(reply) {
			t.Fatal("joined writes as root")
		}
	}
	if store.Status() != before {
		t.Fatal("the drive changed")
	}
	// A forged goodbye does not cut the kernel off, and a guess does not undo a
	// real one.
	if s := status(call(intruder, rpcMount, 3, 0, rpcString(rpcExport))); s != 99999 && s != 0 {
		t.Fatal("goodbye", s)
	}
	call(intruder, rpcNFS, 1, 0, args(bytes.Repeat([]byte{7}, 32)))
	if !rpc.Unmounted() {
		t.Fatal("a guessed handle counts as the kernel")
	}
	// The control: each of these calls is valid, and works for the owner.
	for _, w := range changes {
		if s := status(call(kernel, rpcNFS, w.proc, 501, w.args)); s != 0 {
			t.Fatal("not a valid control, procedure", w.proc, s)
		}
	}
}
