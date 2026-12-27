package nfs3

import (
	"bytes"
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

// A fresh workspace and helper per case. All RPCs use net.Pipe. The only
// HTTP traffic is to the synthetic store in this test process.
func TestBatchFromZero(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		mode                 uint32
		secondStable         bool
		wantBatches, wantRev uint64
		secondStatus         uint32
		want                 string
	}{
		{"ordinary", 0600, false, 1, 2, 0, "ab\x00xyz"},
		{"stable-boundary", 0600, true, 0, 3, 0, "ab\x00xyz"},
		{"read-only-grant", 0400, false, 0, 2, 13, "ab\x00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			dir, err := filepath.EvalSymlinks(t.TempDir())
			must(err)
			must(os.Chmod(dir, 0700))
			path := filepath.Join(dir, "server")
			const quota = 8 << 20
			store, err := drive.CreateJournal(path, quota)
			must(err)
			closed := false
			defer func() {
				if !closed {
					store.Close()
				}
			}()
			api := httptest.NewServer(store)
			defer api.Close()
			c, err := bridge.New(api.URL, "synthetic", "test")
			must(err)
			defer c.Close()
			must(c.Open(ctx, filepath.Join(dir, "journal"), false))
			b, root, err := NewDriveBackend(ctx, c)
			must(err)
			f, status := b.Do(ctx, Request{Proc: 8, Handle: root, Name: "file", Mode: &tc.mode, Unchecked: true})
			if status != 0 || len(f.Handle) != 32 || store.Status().Revision != 1 {
				t.Fatal(status, f)
			}
			service := Service{Backend: b, Stable: true, Verifier: [8]byte{1}}
			rpc, err := NewRPC(rpcExport, 501, root, service.Call)
			must(err)
			rpc.mounted = true
			rpc.EnableWriteBatching()
			rpc.EnableContiguousWrites(b)
			conn := rpcPipe(t, rpc)
			a, b2 := batchCall(11, 0, "ab\x00"), batchCall(12, 3, "xyz")
			copy(a[68:100], f.Handle)
			copy(b2[68:100], f.Handle)
			if tc.secondStable {
				binary.BigEndian.PutUint32(b2[112:], 2)
			}
			if tc.mode == 0400 {
				if b.initial[f.Entry.Inode] == 0 {
					t.Fatal("missing one-shot grant")
				}
				// Simulate even a grant becoming available after batch preflight.
				alone := Service{Backend: b, Stable: true, Verifier: service.Verifier} // its refusal is not part of the exchange
				body := alone.Call(context.WithValue(ctx, zeroBatchKey{}, true), 7, a[64:])
				if !bytes.Equal(body, fail3(7, 13)) || store.Status().Revision != 1 {
					t.Fatal("grant used by combined request")
				}
			}
			_, err = conn.Write(append(framed(a), framed(b2)...))
			must(err)
			first, err := rpcRead(conn)
			must(err)
			if tc.wantBatches > 0 {
				// Before allowing the second response past net.Pipe, both payloads
				// must already exist as one authenticated mutation.
				e, err := c.Stat(ctx, "/file")
				must(err)
				data, err := c.Read(ctx, e, 0, int(e.Size))
				must(err)
				if string(data) != tc.want || store.Status().Revision != 2 {
					t.Fatal(e, string(data))
				}
			}
			second, err := rpcRead(conn)
			must(err)
			for i, reply := range [][]byte{first, second} {
				code := uint32(0)
				if i == 1 {
					code = tc.secondStatus
				}
				if !bytes.HasPrefix(reply, rpcWords(uint32(11+i), 1, 0, 0, 0, 0, code)) {
					t.Fatalf("reply %x", reply)
				}
				if code != 0 {
					if len(reply) != 36 {
						t.Fatal("unexpected error body")
					}
				} else if len(reply) != 136 || !bytes.Equal(reply[120:128], rpcWords(3, 2)) || !bytes.Equal(reply[128:], service.Verifier[:]) {
					t.Fatalf("write result %x", reply)
				}
			}
			must(rpcExchange(conn, a, first))
			must(rpcExchange(conn, b2, second))
			changed := bytes.Clone(a)
			changed[120] ^= 1
			must(rpcExchange(conn, changed, rpcWords(11, 1, 0, 0, 0, 4)))
			if groups, calls := rpc.WriteBatchStats(); groups != tc.wantBatches || calls != 2*groups {
				t.Fatal(groups, calls)
			}
			result, status := b.Do(ctx, Request{Proc: 21, Handle: f.Handle})
			if status != 0 || !result.Synced || store.Status().Revision != tc.wantRev {
				t.Fatal(status, result.Synced, store.Status())
			}
			api.Close()
			must(store.Close())
			closed = true
			reopened, err := drive.OpenExisting(path, quota)
			must(err)
			defer reopened.Close()
			probe := httptest.NewServer(reopened)
			defer probe.Close()
			client, err := bridge.New(probe.URL, "synthetic", "test")
			must(err)
			defer client.Close()
			e, err := client.Stat(ctx, "/file")
			must(err)
			data, err := client.Read(ctx, e, 0, int(e.Size))
			must(err)
			if reopened.Status().Revision != tc.wantRev || e.Mode != tc.mode || e.Size != int64(len(tc.want)) || string(data) != tc.want {
				t.Fatal(e, string(data))
			}
		})
	}
}
