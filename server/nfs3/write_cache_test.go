package nfs3

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// Exercise the ordinary inspected NFS caller against the real bridge,
// journal and store. No hold, mount, external endpoint or client input.
func TestNFSWriteThroughWarmRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := drive.Open(filepath.Join(dir, "store"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	api := httptest.NewServer(store)
	defer api.Close()
	client, err := bridge.New(api.URL, "workspace", "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err = client.Open(ctx, filepath.Join(dir, "journal"), false); err != nil {
		t.Fatal(err)
	}
	b, root, err := NewDriveBackend(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	b.inspect = true
	call := func(request Request, want uint32) Result {
		t.Helper()
		out, code := b.Do(ctx, request)
		if code != want {
			t.Fatalf("procedure %d status %d want %d", request.Proc, code, want)
		}
		return out
	}
	expected := bytes.Repeat([]byte("01234567"), 8192)
	f := call(Request{Proc: 8, Handle: root, Name: "image"}, 0)
	write := Request{Proc: 7, Handle: f.Handle, Data: bytes.Clone(expected), Count: uint32(len(expected))}
	out := call(write, 0)
	if !out.Synced || out.Entry.Inode != f.Entry.Inode || out.Entry.Version != 2 || client.CacheStats().CleanBytes != len(expected) {
		t.Fatal("WRITE with a synced receipt must not need COMMIT", out.Synced, client.CacheStats())
	}
	write.Data[0] ^= 1
	if !call(Request{Proc: 21, Handle: f.Handle}, 0).Synced {
		t.Fatal("COMMIT")
	}
	mtime := int64(1700000000000000000)
	attr := call(Request{Proc: 2, Handle: f.Handle, Mtime: &mtime}, 0)
	if attr.Entry.Version != 3 || attr.Entry.ModifiedNs != mtime {
		t.Fatal("mtime")
	}
	before := client.CacheStats()
	read := Request{Proc: 6, Handle: f.Handle, Count: uint32(len(expected))}
	got := call(read, 0)
	after := client.CacheStats()
	if got.Entry.Version != 3 || !got.EOF || !bytes.Equal(got.Data, expected) || after.Requests-before.Requests != 1 || after.ResponseBodyBytes-before.ResponseBodyBytes > 1024 || after.Hits != before.Hits+1 || after.CleanBytes != len(expected) || after.Entries != 1 {
		t.Fatalf("conditional read version=%d len=%d EOF=%t stats=%+v", got.Entry.Version, len(got.Data), got.EOF, after)
	}
	t.Logf("READ payload=%d verified bytes, response body=%d bytes, requests=%d", len(expected), after.ResponseBodyBytes-before.ResponseBodyBytes, after.Requests-before.Requests)
	mode := uint32(0200)
	call(Request{Proc: 2, Handle: f.Handle, Mode: &mode}, 0)
	if denied := call(read, 13); denied.Data != nil {
		t.Fatal("cache bypassed chmod")
	}
}
