package nfs3

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	"volumi.local/server/bridge"
	"volumi.local/server/drive"
	"volumi.local/server/writequeue"
)

// Compare the same eight buffered, independent UNSTABLE writes followed
// by a COMMIT. This measures the handler and journal, not kernel scheduling.
func TestBufferedQueueCost(t *testing.T) {
	for _, group := range []bool{false, true} {
		t.Run(fmt.Sprint(group), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			must := func(e error) {
				t.Helper()
				if e != nil {
					t.Fatal(e)
				}
			}
			root, e := filepath.EvalSymlinks(t.TempDir())
			must(e)
			root, e = os.MkdirTemp(root, "private-")
			must(e)
			store, e := drive.CreateJournal(filepath.Join(root, "store"), 8<<20)
			must(e)
			defer store.Close()
			var calls atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/hold" {
					fmt.Fprint(w, `{"held":true,"revision":0}`)
					return
				}
				if r.Method == "POST" && r.URL.Path == "/v1/stable-mutations" {
					calls.Add(1)
					time.Sleep(15 * time.Millisecond)
				}
				store.ServeHTTP(w, r)
			}))
			defer api.Close()
			c, e := bridge.New(api.URL, "fixture", "test")
			must(e)
			defer c.Close()
			must(c.Open(ctx, filepath.Join(root, "journal"), false))
			must(c.UseStableMutations(ctx))
			_, e = c.AcquireHold(ctx)
			must(e)
			q, e := writequeue.Open(filepath.Join(root, "q"), "fixture", 32<<20)
			must(e)
			defer q.Close()
			b, h, e := NewDriveBackend(ctx, c)
			must(e)
			must(b.EnableLocalWrites(q))
			svc := Service{Backend: b, Stable: true, Verifier: [8]byte{1}}
			rpc, e := NewRPC(rpcExport, 501, h, svc.Call)
			must(e)
			rpc.mounted = true
			rpc.EnableSmallFiles(b, &svc)
			var handles, msgs, payloads [][]byte
			var buf []byte
			for i := 0; i < 8; i++ {
				f, code := b.Do(ctx, Request{Proc: 8, Name: fmt.Sprintf("file%d", i), Handle: h})
				if code != 0 {
					t.Fatal(code)
				}
				handles = append(handles, f.Handle)
				raw := bytes.Repeat([]byte{byte(i), 0, 255}, 1024)
				payloads = append(payloads, raw)
				m := batchCall(uint32(i+1), 0, string(raw))
				copy(m[68:100], f.Handle)
				msgs = append(msgs, m)
				if i > 0 {
					buf = append(buf, framed(m)...)
				}
			}
			in := bufio.NewReaderSize(bytes.NewReader(buf), len(buf))
			_, e = in.Peek(len(buf))
			must(e)
			start := time.Now()
			if group {
				replies := rpc.tryBatch(ctx, msgs[0], in)
				if len(replies) != 8 || in.Buffered() != 0 {
					t.Fatal("not batched", len(replies))
				}
				for i, r := range replies {
					want := append(rpcWords(uint32(i+1), 1, 0, 0, 0, 0, 0, 0, 0, 3072, 0), svc.Verifier[:]...)
					if !bytes.Equal(r, want) {
						t.Fatal("not UNSTABLE", i)
					}
				}
			} else {
				for i, h := range handles {
					result, status := b.Do(ctx, Request{Proc: 7, Handle: h, Data: payloads[i], Count: 3072})
					if status != 0 || result.Synced {
						t.Fatal("single", status)
					}
				}
			}
			staged := time.Since(start)
			barrier, status := b.Do(ctx, Request{Proc: 21, Handle: handles[0]})
			elapsed := time.Since(start)
			want := int32(8)
			if group {
				want = 1
			}
			if status != 0 || !barrier.Synced || calls.Load() != want || q.Bytes() != 0 || store.Status().Revision != 8+uint64(want) {
				t.Fatal("commit", status, calls.Load())
			}
			for i, data := range payloads {
				entry, e := c.Stat(ctx, fmt.Sprintf("/file%d", i))
				must(e)
				actual, e := c.Read(ctx, entry, 0, len(data))
				must(e)
				if !bytes.Equal(actual, data) || entry.Size != int64(len(data)) {
					t.Fatal("bytes", i)
				}
			}
			t.Log("staged", staged, "through COMMIT", elapsed, "stable posts", calls.Load())
		})
	}
}
