package nfs3

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestQueuedCloseAndCommit(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost-reply-%t", lost), func(t *testing.T) {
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
			store, err := drive.CreateJournal(filepath.Join(dir, "store"), 64<<20)
			must(err)
			defer store.Close()
			var blocked atomic.Bool
			entered, release := make(chan struct{}), make(chan struct{})
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if len(r.Header.Get("X-Volumi-Hold")) != 64 {
					w.WriteHeader(403)
					return
				}
				switch r.URL.Path {
				case "/v1/hold":
					fmt.Fprintf(w, `{"held":true,"revision":%d}`, store.Status().Revision)
				case "/v1/mutations":
					if blocked.CompareAndSwap(true, false) {
						close(entered)
						select {
						case <-release:
						case <-ctx.Done():
							w.WriteHeader(503)
							return
						}
						if lost {
							store.ServeHTTP(httptest.NewRecorder(), r)
							w.WriteHeader(503)
							return
						}
					}
					store.ServeHTTP(w, r)
				default:
					store.ServeHTTP(w, r)
				}
			}))
			defer api.Close()
			defer cancel()
			connect := func() *bridge.Client {
				c, e := bridge.New(api.URL, "fixture", "device")
				must(e)
				must(c.Open(ctx, filepath.Join(dir, "bridge"), false))
				_, e = c.AcquireHold(ctx)
				must(e)
				return c
			}
			open := func() *writequeue.Queue {
				q, e := writequeue.Open(filepath.Join(dir, "queue"), "fixture", 16<<20)
				must(e)
				return q
			}
			c := connect()
			defer c.Close()
			q := open()
			defer q.Close()
			b, root, err := NewDriveBackend(ctx, c)
			must(err)
			must(b.EnableLocalWrites(q))
			f, code := b.Do(ctx, Request{Proc: 8, Handle: root, Name: "hot"})
			if code != 0 {
				t.Fatal(code)
			}
			data := bytes.Repeat([]byte{0, 1, 2, 3}, 4096)
			blocked.Store(true)
			written, code := b.Do(ctx, Request{Proc: 7, Handle: f.Handle, Data: data, Count: uint32(len(data))})
			if code != 0 || written.Synced || q.Bytes() <= int64(len(data)) {
				t.Fatal("not locally staged", code, written.Synced, q.Bytes())
			}
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if b.QueueIdle() || store.Status().Revision != 1 {
				t.Fatal("upload not blocked")
			}
			data[0] = 77
			read, code := b.Do(ctx, Request{Proc: 6, Handle: f.Handle, Offset: 0, Count: 65536})
			if code != 0 || !read.EOF || len(read.Data) != len(data) || read.Data[0] != 0 || !bytes.Equal(read.Data[1:], data[1:]) {
				t.Fatal("local read", code)
			}
			done := make(chan bool, 1)
			go func() { out, st := b.Do(ctx, Request{Proc: 21, Handle: f.Handle}); done <- st == 0 && out.Synced }()
			select {
			case <-done:
				t.Fatal("early commit")
			case <-time.After(30 * time.Millisecond):
			}
			close(release)
			select {
			case success := <-done:
				if success == lost || b.QueueIdle() != success {
					t.Fatal("wrong COMMIT", success)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if lost {
				if q.Bytes() == 0 {
					t.Fatal("lost queue head")
				}
				must(c.Close())
				must(q.Close())
				c = connect()
				defer c.Close()
				q = open()
				defer q.Close()
				must(ReplayWrites(ctx, c, q))
			} else {
				must(b.Drain(ctx))
			}
			if q.Bytes() != 0 || store.Status().Revision != 2 {
				t.Fatal("duplicate or missing revision")
			}
			entry, err := c.Stat(ctx, "/hot")
			must(err)
			actual, err := c.Read(ctx, entry, 0, len(data))
			must(err)
			data[0] = 0
			if !bytes.Equal(actual, data) {
				t.Fatal("server payload mismatch")
			}
			encoded, _ := json.Marshal(store.Status())
			t.Log("exact 16KiB local before upload, COMMIT waited, remote", string(encoded))
		})
	}
}
