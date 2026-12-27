package nfs3

import (
	"context"
	"encoding/binary"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// Use the real service and journal across a framed pipeline. The store must
// already contain all constituent bytes at the first reply, at one revision.
func TestBatchJournal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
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
	store, err := drive.Open(filepath.Join(dir, "store"), 8<<20)
	must(err)
	defer store.Close()
	api := httptest.NewServer(store)
	defer api.Close()
	c, err := bridge.New(api.URL, "synthetic", "test")
	must(err)
	must(c.Open(ctx, filepath.Join(dir, "journal"), false))
	defer c.Close()
	must(c.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/file", Data: []byte("x")}))
	b, root, err := NewDriveBackend(ctx, c)
	must(err)
	h, status := b.Do(ctx, Request{Proc: 3, Handle: root, Name: "file"})
	if status != 0 {
		t.Fatal(status)
	}
	service := Service{Backend: b, Stable: true, Verifier: [8]byte{1}}
	rpc, err := NewRPC(rpcExport, 501, root, service.Call)
	must(err)
	rpc.mounted = true
	rpc.EnableWriteBatching()
	conn := rpcPipe(t, rpc)
	a, z := batchCall(11, 1, "one"), batchCall(12, 4, "second")
	copy(a[68:100], h.Handle)
	copy(z[68:100], h.Handle)
	_, err = conn.Write(append(framed(a), framed(z)...))
	must(err)
	first, err := rpcRead(conn)
	must(err)
	if len(first) != 136 || binary.BigEndian.Uint32(first[24:]) != 0 || binary.BigEndian.Uint32(first[120:]) != 3 {
		t.Fatalf("first %x", first)
	}
	entry, err := c.Stat(ctx, "/file")
	must(err)
	if store.Status().Revision != 2 || entry.Size != 10 {
		t.Fatal(store.Status(), entry)
	}
	content, err := c.Read(ctx, entry, 0, 10)
	must(err)
	if string(content) != "xonesecond" {
		t.Fatal(string(content))
	}
	second, err := rpcRead(conn)
	must(err)
	if len(second) != 136 || binary.BigEndian.Uint32(second[24:]) != 0 || binary.BigEndian.Uint32(second[120:]) != 6 {
		t.Fatalf("second %x", second)
	}
	must(rpcExchange(conn, a, first))
	must(rpcExchange(conn, z, second))
	if _, status = b.Do(ctx, Request{Proc: 21, Handle: h.Handle}); status != 0 || store.Status().Revision != 2 {
		t.Fatal("commit", status)
	}
}
