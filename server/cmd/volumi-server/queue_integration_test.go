package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
	"volumi.local/server/nfs3"
	"volumi.local/server/writequeue"
)

// Real gateway, writer tickets, queue, and store. Only the response loss
// and fixed per-request latency are synthetic. All traffic is loopback.
func TestStableQueueRecovery(t *testing.T) {
	for _, fault := range []string{"before", "after", "malformed", "plain", "combined"} {
		t.Run(fault, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			root, cfg := newFixture(t)
			g, s := openFixtureGateway(t, root, cfg)
			a, b := pairFixture(t, root)["token"], pairFixture(t, root)["token"]
			if holdRequest(g, a, "", "POST", "/v1/mutations", firstCreate).Code != 200 {
				t.Fatal("seed")
			}
			var active atomic.Pointer[gateway]
			active.Store(g)
			var calls atomic.Int32
			var fail atomic.Bool
			var old atomic.Value
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/hold":
					old.Store(r.Header.Get(holdHeader))
				case "/v1/stable-mutations", "/v1/mutations", "/v1/stable":
					calls.Add(1)
					time.Sleep(15 * time.Millisecond)
				}
				if r.Method == "POST" && r.URL.Path == "/v1/stable-mutations" && fail.Swap(false) {
					if fault != "before" {
						rec := httptest.NewRecorder()
						active.Load().ServeHTTP(rec, r)
						if rec.Code != 200 {
							t.Errorf("write %d", rec.Code)
						}
						if fault == "malformed" {
							fmt.Fprint(w, strings.TrimSuffix(strings.TrimSpace(rec.Body.String()), "}")+`,"stable":true}`)
							return
						}
					}
					w.WriteHeader(503)
					return
				}
				active.Load().ServeHTTP(w, r)
			}))
			defer api.Close()
			dir, err := filepath.EvalSymlinks(t.TempDir())
			must(err)
			dir, err = os.MkdirTemp(dir, "private-")
			must(err)
			journal := filepath.Join(dir, "journal")
			open := func() (*bridge.Client, *writequeue.Queue) {
				cl, e := bridge.New(api.URL, cfg.Workspace, a)
				must(e)
				must(cl.OpenDurable(ctx, journal))
				path := filepath.Join(journal, "pending-writes")
				must(cl.CheckQueueLocation(journal, path))
				q, e := writequeue.Open(path, cfg.Workspace, 1<<20)
				must(e)
				if q.Bytes() > 0 {
					must(cl.RequireActiveTicket(journal))
				}
				_, e = cl.AcquireDurableHold(ctx, journal)
				must(e)
				must(cl.Reconcile(ctx, false))
				if fault != "plain" {
					must(cl.UseStableMutations(ctx))
				}
				t.Cleanup(func() { q.Close(); cl.Close() })
				return cl, q
			}
			cl, q := open()
			data := bytes.Repeat([]byte("A\x00B"), 1024)
			stage := func(i int) {
				data[0] = byte(i)
				must(q.Append(drive.Mutation{ID: fmt.Sprintf("%032x", i), ExpectedRevision: uint64(i), Ops: []drive.Operation{{Kind: "write", Path: "/first", Data: data}}}))
			}
			if fault == "plain" || fault == "combined" {
				for i := 1; i <= 8; i++ {
					stage(i)
				}
				calls.Store(0)
				start := time.Now()
				must(nfs3.ReplayWrites(ctx, cl, q))
				t.Log("8 writes, simulated 15 ms/request", calls.Load(), time.Since(start))
				want := int32(8)
				if fault == "plain" {
					want *= 2
				}
				if calls.Load() != want || q.Bytes() != 0 || s.Status().Revision != 9 {
					t.Fatal("request or revision count")
				}
			} else {
				stage(1)
				fail.Store(true)
				if nfs3.ReplayWrites(ctx, cl, q) == nil || q.Bytes() == 0 {
					t.Fatal("ambiguous head retired")
				}
				want := uint64(2)
				if fault == "before" {
					want = 1
				}
				if s.Status().Revision != want {
					t.Fatal("wrong boundary")
				}
				must(q.Close())
				must(cl.Close())
				must(s.Close())
				g, s = openFixtureGateway(t, root, cfg)
				active.Store(g)
				if holdRequest(g, b, strings.Repeat("b", 64), "POST", "/v1/hold", "").Code != 409 {
					t.Fatal("takeover")
				}
				cl, q = open()
				must(nfs3.ReplayWrites(ctx, cl, q))
				if q.Bytes() != 0 || s.Status().Revision != 2 {
					t.Fatal("replay revision")
				}
			}
			entry, e := cl.Stat(ctx, "/first")
			must(e)
			got, e := cl.Read(ctx, entry, 0, len(data))
			must(e)
			if !bytes.Equal(got, data) || entry.Size != int64(len(data)) {
				t.Fatal("readback")
			}
			must(cl.ReleaseDurableHold(ctx, journal))
			if holdRequest(g, b, strings.Repeat("b", 64), "POST", "/v1/hold", "").Code != 200 {
				t.Fatal("handoff")
			}
			rev := s.Status().Revision
			body := fmt.Sprintf(`{"id":"late","expectedRevision":%d,"ops":[{"kind":"write","path":"/first","data":"WA=="}]}`, rev)
			for _, route := range []string{"/v1/mutations", "/v1/stable-mutations", "/v1/hold"} {
				if holdRequest(g, a, old.Load().(string), "POST", route, bodyIfWrite(route, body)).Code != 409 || s.Status().Revision != rev {
					t.Fatal("stale A", route)
				}
			}
		})
	}
}
func bodyIfWrite(route, body string) string {
	if route == "/v1/hold" {
		return ""
	}
	return body
}

// Exit after the NFS backend replied UNSTABLE, while the matched server
// has published the bytes but has not sent its response. No deferred Close
// or orderly session cleanup executes in the child.
func TestExitWithInflightQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	data := []byte("staged\x00content")
	type args struct{ URL, Workspace, Token, Root string }
	open := func(a args, resume bool) (*bridge.Client, *writequeue.Queue) {
		cl, e := bridge.New(a.URL, a.Workspace, a.Token)
		must(e)
		must(cl.OpenDurable(ctx, a.Root))
		dir := filepath.Join(a.Root, "pending-writes")
		must(cl.CheckQueueLocation(a.Root, dir))
		q, e := writequeue.Open(dir, a.Workspace, 32<<20)
		must(e)
		if resume {
			must(cl.RequireActiveTicket(a.Root))
		}
		_, e = cl.AcquireDurableHold(ctx, a.Root)
		must(e)
		must(cl.Reconcile(ctx, false))
		must(cl.UseStableMutations(ctx))
		return cl, q
	}
	if os.Getenv("VOLUMI_QUEUE_EXIT_CHILD") == "1" {
		var a args
		dec := json.NewDecoder(os.Stdin)
		must(dec.Decode(&a))
		cl, q := open(a, false)
		backend, root, e := nfs3.NewDriveBackend(ctx, cl)
		must(e)
		must(backend.EnableLocalWrites(q))
		f, code := backend.Do(ctx, nfs3.Request{Proc: 8, Handle: root, Name: "early"})
		if code != 0 {
			t.Fatal("create", code)
		}
		result, code := backend.Do(ctx, nfs3.Request{Proc: 7, Handle: f.Handle, Data: data, Count: uint32(len(data))})
		if code != 0 || result.Synced || q.Bytes() == 0 {
			t.Fatal("local admission", code)
		}
		var ready bool
		must(dec.Decode(&ready))
		if !ready || q.Bytes() == 0 {
			t.Fatal("retired before receipt")
		}
		os.Exit(73)
	}
	root, cfg := newFixture(t)
	g, s := openFixtureGateway(t, root, cfg)
	a, b := pairFixture(t, root)["token"], pairFixture(t, root)["token"]
	var active atomic.Pointer[gateway]
	active.Store(g)
	published := make(chan int, 1)
	var once atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/v1/stable-mutations" && once.CompareAndSwap(false, true) {
			recorder := httptest.NewRecorder()
			active.Load().ServeHTTP(recorder, r)
			published <- recorder.Code
			select {
			case <-ctx.Done():
			case <-r.Context().Done():
			}
			return
		}
		active.Load().ServeHTTP(w, r)
	}))
	defer api.Close()
	defer cancel()
	dir, e := filepath.EvalSymlinks(t.TempDir())
	must(e)
	dir, e = os.MkdirTemp(dir, "exit-")
	must(e)
	info := args{api.URL, cfg.Workspace, a, filepath.Join(dir, "journal")}
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestExitWithInflightQueue$")
	child.Env = append(os.Environ(), "VOLUMI_QUEUE_EXIT_CHILD=1")
	pipe, e := child.StdinPipe()
	must(e)
	child.Stdout = os.Stderr
	child.Stderr = os.Stderr
	must(child.Start())
	enc := json.NewEncoder(pipe)
	must(enc.Encode(info))
	select {
	case code := <-published:
		if code != 200 {
			t.Fatal(code)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	must(enc.Encode(true))
	must(pipe.Close())
	if exit, ok := child.Wait().(*exec.ExitError); !ok || exit.ExitCode() != 73 {
		t.Fatal("child failed", exit)
	}
	must(s.Close())
	g, s = openFixtureGateway(t, root, cfg)
	active.Store(g)
	if holdRequest(g, b, strings.Repeat("b", 64), "POST", "/v1/hold", "").Code != 409 {
		t.Fatal("takeover after exit")
	}
	cl, q := open(info, true)
	defer cl.Close()
	defer q.Close()
	m, ok, e := q.Head()
	must(e)
	if !ok || m.ExpectedRevision != 1 || len(m.Ops) != 1 || !bytes.Equal(m.Ops[0].Data, data) {
		t.Fatal("lost head")
	}
	must(nfs3.ReplayWrites(ctx, cl, q))
	entry, e := cl.Stat(ctx, "/early")
	must(e)
	actual, e := cl.Read(ctx, entry, 0, len(data))
	must(e)
	if !bytes.Equal(actual, data) || entry.Size != int64(len(data)) || s.Status().Revision != 2 || q.Bytes() != 0 {
		t.Fatal("restart mismatch")
	}
	must(cl.ReleaseDurableHold(ctx, info.Root))
}
