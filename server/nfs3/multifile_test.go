package nfs3

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

func TestSmallFileTransport(t *testing.T) {
	for _, scenario := range []string{"success", "lost-receipt", "no-publication", "quota", "boundary"} {
		t.Run(scenario, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			dir, err := filepath.EvalSymlinks(t.TempDir())
			must(err)
			must(os.Chmod(dir, 0700))
			root, journal := filepath.Join(dir, "server"), filepath.Join(dir, "journal")
			const quota = 8 << 20
			store, err := drive.CreateJournal(root, quota)
			must(err)
			var active atomic.Pointer[drive.Store]
			active.Store(store)
			defer func() { active.Load().Close() }()
			var broken atomic.Bool
			var posts atomic.Int32
			bodies := make(chan []byte, 3)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				current := active.Load()
				if r.URL.Path == "/v1/hold" {
					fmt.Fprintf(w, `{"held":true,"revision":%d}`, current.Status().Revision)
					return
				}
				if r.URL.Path == "/v1/mutations" {
					n := posts.Add(1)
					if n > 2 {
						raw, err := io.ReadAll(r.Body)
						if err != nil {
							t.Error(err)
						}
						bodies <- raw
						r.Body = io.NopCloser(bytes.NewReader(raw))
					}
				}
				if broken.Load() {
					if scenario == "quota" {
						w.WriteHeader(507)
						fmt.Fprint(w, `{"error":"ENOSPC"}`)
						return
					}
					if scenario == "lost-receipt" && r.URL.Path == "/v1/mutations" {
						rr := httptest.NewRecorder()
						current.ServeHTTP(rr, r)
						if rr.Code != 200 {
							t.Error("publication failed", rr.Code)
						}
					}
					w.WriteHeader(503)
					return
				}
				current.ServeHTTP(w, r)
			}))
			defer api.Close()
			c, err := bridge.New(api.URL, "workspace", "test")
			must(err)
			defer c.Close()
			must(c.Open(ctx, journal, false))
			_, err = c.AcquireHold(ctx)
			must(err)
			for i, name := range []string{"/a", "/b"} {
				must(c.Apply(ctx, uint64(i), drive.Operation{Kind: "create", Path: name, Data: []byte("x")}))
			}
			b, rootHandle, err := NewDriveBackend(ctx, c)
			must(err)
			verifier := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
			svc := Service{Backend: b, Stable: true, Verifier: verifier}
			rpc, err := NewRPC(rpcExport, 501, rootHandle, svc.Call)
			must(err)
			rpc.mounted = true
			rpc.EnableSmallFiles(b, &svc)
			if rpc.small == nil {
				t.Fatal("not enabled")
			}
			var requests [][]byte
			var handles [][]byte
			for i, name := range []string{"a", "b"} {
				file, status := b.Do(ctx, Request{Proc: 3, Name: name, Handle: rootHandle})
				if status != 0 {
					t.Fatal(status)
				}
				handles = append(handles, file.Handle)
				msg := batchCall(uint32(i+1), uint64(i*3), []string{"hello", "tail"}[i])
				copy(msg[68:100], file.Handle)
				requests = append(requests, msg)
			}
			if scenario == "boundary" {
				noBatch := func(a, z []byte) {
					t.Helper()
					frame := framed(z)
					in := bufio.NewReader(bytes.NewReader(frame))
					_, err := in.Peek(len(frame))
					must(err)
					if replies := rpc.tryBatch(ctx, a, in); len(replies) != 0 || in.Buffered() != len(frame) || active.Load().Status().Revision != 2 || posts.Load() != 2 {
						t.Fatal("unexpected batch")
					}
				}
				a, z := requests[0], requests[1]
				id := b.handles[string(handles[1])]
				b.initial[id] = 1
				noBatch(a, z)
				delete(b.initial, id)
				b.fence = 2
				noBatch(a, z)
				b.fence = 0
				b.aliases[id]["/also"] = struct{}{}
				noBatch(a, z)
				delete(b.aliases[id], "/also")
				zrec := b.view.entries["/b"].Value.(*sessionRecord)
				prior := zrec.entry
				zrec.entry.Mode = 0400
				noBatch(a, z)
				zrec.entry = prior
				zrec.entry.Links = 2
				noBatch(a, z)
				zrec.entry = prior
				zrec.entry.Kind = "dir"
				noBatch(a, z)
				zrec.entry = prior
				bad := bytes.Clone(z)
				copy(bad[68:100], a[68:100])
				noBatch(a, bad)
				for _, offset := range []int{0, 20, 44, 48, 68, 112} {
					bad := bytes.Clone(z)
					binary.BigEndian.PutUint32(bad[offset:], 1)
					noBatch(a, bad)
				}
				rpc.retained = rpcBudget - rpcLimit
				noBatch(a, z)
				rpc.retained = 0
				rpc.seen[2] = rpcRecord{}
				noBatch(a, z)
				delete(rpc.seen, 2)
				b.view.reset()
				noBatch(a, z)
				return
			}
			broken.Store(scenario != "success")
			conn := rpcPipe(t, rpc)
			_, err = conn.Write(append(framed(requests[0]), framed(requests[1])...))
			must(err)
			status := uint32(0)
			if scenario == "quota" {
				status = 28
			} else if scenario != "success" {
				status = jukebox // nothing was called done, macOS repeats both
			}
			for i, msg := range requests {
				got, err := rpcRead(conn)
				must(err)
				want := rpcWords(uint32(i+1), 1, 0, 0, 0, 0, status, 0, 0)
				if status == 0 {
					want = append(want, rpcWords(uint32(5-i), 2)...)
					want = append(want, verifier[:]...)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("wire %x want %x", got, want)
				}
				if i == 1 {
					// Drain both original responses before writing any retransmissions.
					first := rpcWords(1, 1, 0, 0, 0, 0, status, 0, 0)
					if status == 0 {
						first = append(first, rpcWords(5, 2)...)
						first = append(first, verifier[:]...)
					}
					must(rpcExchange(conn, requests[0], first))
					must(rpcExchange(conn, msg, want))
					for j, req := range requests {
						wrong := bytes.Clone(req)
						wrong[120] ^= 1
						must(rpcExchange(conn, wrong, rpcWords(uint32(j+1), 1, 0, 0, 0, 4)))
					}
				}
			}
			for _, h := range handles {
				if svc.refused.recent(h) != (scenario == "quota") {
					t.Fatal("refusal not noted")
				}
			}
			batches, records, accepted, failed := rpc.SmallFileStats()
			if batches != 1 || records != 2 || posts.Load() != 3 || (status == 0 && (accepted != 9 || failed != 0)) || (status != 0 && (accepted != 0 || failed != 2)) {
				t.Fatal(batches, records, accepted, failed, posts.Load())
			}
			state, id, err := bridge.PendingID(journal, "workspace")
			must(err)
			if status == jukebox {
				if state != "pending" || id == "" {
					t.Fatal(state)
				}
				if err := c.Apply(ctx, 2, drive.Operation{Kind: "create", Path: "/later"}); !errors.Is(err, bridge.ErrPending) {
					t.Fatal(err)
				}
			} else if state != "idle" {
				t.Fatal(state)
			}
			broken.Store(false)
			if status == 0 {
				for i, h := range handles {
					value, st := b.Do(ctx, Request{Proc: 6, Handle: h, Count: 10})
					if st != 0 || !value.EOF || string(value.Data) != []string{"hello", "x\x00\x00tail"}[i] {
						t.Fatal(st, value)
					}
					commit, st := b.Do(ctx, Request{Proc: 21, Handle: h})
					if st != 0 || !commit.Synced {
						t.Fatal(st, commit)
					}
				}
			}
			must(c.Close())
			must(store.Close())
			next, err := drive.OpenExisting(root, quota)
			must(err)
			active.Store(next)
			err = c.Open(ctx, journal, false)
			if scenario == "no-publication" {
				if !errors.Is(err, bridge.ErrPending) || next.Status().Revision != 2 || posts.Load() != 3 {
					t.Fatal(err)
				}
				must(c.RetryID(ctx, id))
				if posts.Load() != 4 || !bytes.Equal(<-bodies, <-bodies) {
					t.Fatal("replay changed request")
				}
			} else {
				must(err)
				if posts.Load() != 3 {
					t.Fatal("unexpected duplicate")
				}
			}
			expected := []string{"hello", "x\x00\x00tail"}
			revision := uint64(3)
			if scenario == "quota" {
				expected = []string{"x", "x"}
				revision = 2
			}
			if next.Status().Revision != revision {
				t.Fatal(next.Status())
			}
			for i, p := range []string{"/a", "/b"} {
				e, err := c.Stat(ctx, p)
				must(err)
				data, err := c.Read(ctx, e, 0, int(e.Size))
				must(err)
				if e.Size != int64(len(expected[i])) || string(data) != expected[i] {
					t.Fatal(e.Size, string(data))
				}
			}
			must(c.Stable(ctx, revision))
		})
	}
}

// Upper bound for an already pipelined burst, not a mounted client or
// production throughput claim. Report wall time without a flaky threshold.
func TestSmallFileBurst(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("group-%t", batch), func(t *testing.T) {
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
			store, err := drive.CreateJournal(filepath.Join(dir, "store"), 8<<20)
			must(err)
			defer store.Close()
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/hold" {
					fmt.Fprintf(w, `{"held":true,"revision":%d}`, store.Status().Revision)
					return
				}
				store.ServeHTTP(w, r)
			}))
			defer api.Close()
			c, err := bridge.New(api.URL, "fixture", "test")
			must(err)
			defer c.Close()
			must(c.Open(ctx, filepath.Join(dir, "journal"), false))
			const n = 16
			for i := range n {
				must(c.Apply(ctx, uint64(i), drive.Operation{Kind: "create", Path: fmt.Sprintf("/file%d", i)}))
			}
			_, err = c.AcquireHold(ctx)
			must(err)
			b, root, err := NewDriveBackend(ctx, c)
			must(err)
			service := Service{Backend: b, Stable: true, Verifier: [8]byte{42}}
			rpc, err := NewRPC(rpcExport, 501, root, service.Call)
			must(err)
			rpc.mounted = true
			rpc.EnableWriteBatching()
			if batch {
				rpc.EnableSmallFiles(b, &service)
			}
			var burst []byte
			var commits [][]byte
			payload := func(i int) []byte { return bytes.Repeat([]byte{byte(i)}, 4096) }
			for i := range n {
				file, status := b.Do(ctx, Request{Proc: 3, Name: fmt.Sprintf("file%d", i), Handle: root})
				if status != 0 {
					t.Fatal(status)
				}
				msg := batchCall(uint32(i+1), 0, string(payload(i)))
				copy(msg[68:100], file.Handle)
				burst = append(burst, framed(msg)...)
				var args writer3
				args.opaque(file.Handle)
				args.hyper(0)
				args.word(4096)
				commits = append(commits, framed(rpcCall(uint32(n+1+i), rpcNFS, 21, 501, args)))
			}
			conn := rpcPipe(t, rpc)
			before := c.CacheStats()
			start := time.Now()
			_, err = conn.Write(burst)
			must(err)
			for i := range n {
				reply, err := rpcRead(conn)
				must(err)
				if len(reply) < 52 || binary.BigEndian.Uint32(reply) != uint32(i+1) || binary.BigEndian.Uint32(reply[24:]) != 0 ||
					binary.BigEndian.Uint32(reply[len(reply)-16:]) != 4096 || binary.BigEndian.Uint32(reply[len(reply)-12:]) != 2 ||
					!bytes.Equal(reply[len(reply)-8:], service.Verifier[:]) {
					t.Fatal("invalid FILE_SYNC ack", i)
				}
			}
			writeTime := time.Since(start)
			after := c.CacheStats()
			for i, commit := range commits {
				_, err = conn.Write(commit)
				must(err)
				reply, err := rpcRead(conn)
				must(err)
				if len(reply) < 44 || binary.BigEndian.Uint32(reply) != uint32(n+1+i) || binary.BigEndian.Uint32(reply[24:]) != 0 ||
					!bytes.Equal(reply[len(reply)-8:], service.Verifier[:]) {
					t.Fatal("invalid commit", i)
				}
			}
			elapsed := time.Since(start)
			total := c.CacheStats()
			want := uint64(n)
			if batch {
				want = 1
			}
			if store.Status().Revision != n+want || after.JournalPending-before.JournalPending != want {
				t.Fatal("unexpected publications")
			}
			t.Logf("writes=%v writes+commits=%v write_requests=%d total_requests=%d publications=%d", writeTime, elapsed, after.Requests-before.Requests, total.Requests-before.Requests, want)
			for i := range n {
				item, err := c.Stat(ctx, fmt.Sprintf("/file%d", i))
				must(err)
				data, err := c.Read(ctx, item, 0, 4096)
				must(err)
				if item.Size != 4096 || !bytes.Equal(data, payload(i)) {
					t.Fatal("bad readback", i)
				}
			}
		})
	}
}
