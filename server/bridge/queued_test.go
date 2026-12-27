package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"volumi.local/server/drive"
)

func queueExample() drive.Mutation {
	return drive.Mutation{ID: strings.Repeat("a9", 16), ExpectedRevision: 1, Ops: []drive.Operation{
		{Kind: "write", Path: "/one", Data: []byte("one\x00")},
		{Kind: "write", Path: "/two", Data: []byte("new image")},
	}}
}

func TestSendQueuedReplay(t *testing.T) {
	for _, fault := range []string{"lost receipt", "bad digest", "wrong id", "wrong revision", "lost barrier", "bad evidence", "journal damage", "superseded"} {
		t.Run(fault, func(t *testing.T) {
			ctx := context.Background()
			dir := filepath.Join(t.TempDir(), "store")
			journal := privatePath(t)
			store, err := drive.CreateJournal(dir, 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if store != nil {
					store.Close()
				}
			}()
			var active atomic.Pointer[drive.Store]
			active.Store(store)
			var posts, barriers atomic.Int32
			m := queueExample()
			exact, _ := json.Marshal(m)
			// The gateway is mocked. Receipt handling, stable syscall paths and
			// restart are served by the production journal-format store.
			var key string
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if len(r.Header.Get("X-Volumi-Hold")) != 64 || r.Header.Get("X-Volumi-Workspace") != "queue" || r.Header.Get("Authorization") != "Bearer token" {
					t.Error("missing scope")
					w.WriteHeader(403)
					return
				}
				if r.URL.Path == "/v1/hold" {
					key = r.Header.Get("X-Volumi-Hold")
					fmt.Fprint(w, `{"held":true,"revision":0}`)
					return
				}
				if r.Header.Get("X-Volumi-Hold") != key {
					w.WriteHeader(403)
					return
				}
				if r.URL.Path == "/v1/mutations" {
					body, _ := io.ReadAll(r.Body)
					r.Body = io.NopCloser(bytes.NewReader(body))
					if bytes.Equal(body, exact) {
						if posts.Add(1) == 1 {
							recorder := httptest.NewRecorder()
							active.Load().ServeHTTP(recorder, r)
							if recorder.Code != 200 {
								t.Errorf("publication: %d", recorder.Code)
								w.WriteHeader(500)
								return
							}
							var receipt drive.Receipt
							if json.Unmarshal(recorder.Body.Bytes(), &receipt) != nil {
								t.Error("receipt")
							}
							switch fault {
							case "lost receipt":
								w.WriteHeader(503)
								return
							case "wrong id":
								receipt.ID = strings.Repeat("f", 32)
							case "bad digest":
								receipt.Digest = strings.Repeat("e", 64)
							case "wrong revision":
								receipt.Revision = 3
							}
							json.NewEncoder(w).Encode(receipt)
							return
						}
					}
				}
				if r.URL.Path == "/v1/stable" {
					if r.URL.RawQuery != "revision=2" {
						t.Errorf("unexpected barrier %s", r.URL.RawQuery)
					}
					if barriers.Add(1) == 1 {
						switch fault {
						case "lost barrier":
							w.WriteHeader(503)
							return
						case "bad evidence":
							fmt.Fprint(w, `{"revision":3,"revision":2,"stable":true}`)
							return
						case "journal damage":
							if err := os.WriteFile(filepath.Join(journal, "request"), []byte("damaged"), 0600); err != nil {
								t.Error(err)
							}
						}
					}
				}
				active.Load().ServeHTTP(w, r)
			}))
			defer api.Close()
			connect := func(first bool) *Client {
				c, err := New(api.URL, "queue", "token")
				if err != nil {
					t.Fatal(err)
				}
				if err := c.Open(ctx, journal, false); err != nil {
					t.Fatal(err)
				}
				if first {
					if !errors.Is(c.SendQueued(ctx, m), ErrConflict) {
						t.Fatal("missing hold")
					}
					if _, err := c.AcquireHold(ctx); err != nil {
						t.Fatal(err)
					}
				} else {
					// Rebind the fixture's original exclusive writer. Separate hold
					// acquisition/recovery tests cover persistence of the capability.
					c.held = true
					c.hold = key
				}
				t.Cleanup(func() { c.Close() })
				return c
			}
			c := connect(true)
			if err := c.apply(ctx, 0, []drive.Operation{{Kind: "create", Path: "/one"}, {Kind: "create", Path: "/two"}}, false, nil); err != nil {
				t.Fatal(err)
			}
			err = c.SendQueued(ctx, m)
			if fault == "superseded" {
				if err != nil {
					t.Fatal(err)
				}
				if err = c.Apply(ctx, 2, drive.Operation{Kind: "write", Path: "/one", Data: []byte("later")}); err != nil {
					t.Fatal(err)
				}
			} else {
				if err == nil || c.Held() {
					t.Fatal("ambiguous response accepted")
				}
				if !errors.Is(c.SendQueued(ctx, m), ErrConflict) {
					t.Fatal("failed hold reused")
				}
			}
			if fault == "journal damage" {
				if !errors.Is(err, ErrJournal) {
					t.Fatal(err)
				}
				return
			}
			if err = c.Close(); err != nil {
				t.Fatal(err)
			}
			if err = store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err = drive.OpenExisting(dir, 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			active.Store(store)
			c = connect(false)
			err = c.SendQueued(ctx, m)
			if fault == "superseded" {
				if !errors.Is(err, ErrConflict) || store.Status().Revision != 3 || barriers.Load() != 2 {
					t.Fatalf("superseded revision: %v", err)
				}
				return
			}
			if err != nil || store.Status().Revision != 2 || posts.Load() != 2 {
				t.Fatalf("replay failed: %v", err)
			}
			for _, op := range m.Ops {
				item, err := c.StatAtRevision(ctx, op.Path, 2)
				if err != nil || item.Size != int64(len(op.Data)) {
					t.Fatal(item, err)
				}
				data, err := c.Read(ctx, item, 0, len(op.Data))
				if err != nil || !bytes.Equal(data, op.Data) {
					t.Fatal(err)
				}
			}
			m.Ops[0].Data = []byte("not identical")
			if err = c.SendQueued(ctx, m); !errors.Is(err, ErrConflict) || store.Status().Revision != 2 {
				t.Fatal("changed replay accepted", err)
			}
		})
	}
}

func TestSendQueuedValidation(t *testing.T) {
	c := new(Client)
	ctx := context.Background()
	m := queueExample()
	if !errors.Is(c.SendQueued(ctx, m), ErrConflict) {
		t.Fatal("valid write rejected early")
	}
	for _, bad := range []func(*drive.Mutation){
		func(m *drive.Mutation) { m.ID = "../../id" },
		func(m *drive.Mutation) { m.ExpectedRevision = ^uint64(0) },
		func(m *drive.Mutation) { m.Ops = nil },
		func(m *drive.Mutation) { m.Ops[0].Offset = 1 },
		func(m *drive.Mutation) { m.Ops[0].Path = "/a/../b" },
		func(m *drive.Mutation) { m.Ops[0].Path = m.Ops[1].Path },
		func(m *drive.Mutation) { m.Ops[0].Data = nil },
		func(m *drive.Mutation) { m.Ops[0].Kind = "replace" },
		func(m *drive.Mutation) { m.Ops[0].Data = make([]byte, (1<<20)+1) },
		func(m *drive.Mutation) { m.Ops[0].Mode = 0600 },
	} {
		x := queueExample()
		bad(&x)
		if !errors.Is(c.SendQueued(ctx, x), os.ErrInvalid) {
			t.Fatal("unsafe queue entry")
		}
	}
}

func TestSendQueuedBoundaries(t *testing.T) {
	for _, tc := range []struct {
		n, size int
		valid   bool
	}{
		{1, 1, true}, {1, 1 << 20, true}, {4, 1 << 20, true}, {5, 1 << 20, false}, {16, 1, true}, {17, 1, false},
	} {
		m := queueExample()
		m.Ops = nil
		payload := make([]byte, tc.size)
		for i := 0; i < tc.n; i++ {
			m.Ops = append(m.Ops, drive.Operation{Kind: "write", Path: fmt.Sprintf("/%d", i), Data: payload})
		}
		if validQueued(m) != tc.valid {
			t.Fatal(tc)
		}
	}
}

func TestSendQueuedRequiresIdleJournal(t *testing.T) {
	var count atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		fmt.Fprint(w, `{"held":true,"revision":1}`)
	}))
	defer api.Close()
	c, err := New(api.URL, "queue", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	if _, err = c.AcquireHold(ctx); err != nil {
		t.Fatal(err)
	}
	m := queueExample()
	blocked := func() {
		t.Helper()
		if !errors.Is(c.SendQueued(ctx, m), ErrJournal) || count.Load() != 1 {
			t.Fatal("sent without an idle bridge journal")
		}
	}
	blocked()
	if err = c.Open(ctx, privatePath(t), false); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(m)
	if err = c.journal.publish(record{Workspace: c.workspace, Endpoint: c.journalEndpoint, State: "pending", Body: body}); err != nil {
		t.Fatal(err)
	}
	blocked()
	c.journal.frozen = true
	blocked()
}

func TestQueueChecksSamePublication(t *testing.T) {
	for _, damage := range []bool{false, true} {
		t.Run(fmt.Sprint(damage), func(t *testing.T) {
			ctx, _, url, dir := holdFixture(t)
			c := openHolder(t, ctx, url, dir)
			if _, e := c.AcquireDurableHold(ctx, dir); e != nil {
				t.Fatal(e)
			}
			if e := c.Reconcile(ctx, false); e != nil {
				t.Fatal(e)
			}
			if e := c.UseStableMutations(ctx); e != nil {
				t.Fatal(e)
			}
			if e := c.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/one"}); e != nil {
				t.Fatal(e)
			}
			m := queueExample()
			m.Ops = m.Ops[:1]
			before := c.CacheStats()
			if damage {
				path := filepath.Join(dir, "request")
				raw, e := os.ReadFile(path)
				if e != nil {
					t.Fatal(e)
				}
				if e = os.Rename(path, path+".original"); e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(path, raw, 0600); e != nil {
					t.Fatal(e)
				}
				if !errors.Is(c.SendQueued(ctx, m), ErrJournal) {
					t.Fatal("replacement accepted")
				}
				return
			}
			if e := c.SendQueued(ctx, m); e != nil {
				t.Fatal(e)
			}
			after := c.CacheStats()
			if after.JournalDirReused != before.JournalDirReused+2 || after.JournalDirSyncs != before.JournalDirSyncs || after.JournalChecks != before.JournalChecks+2 {
				t.Fatal("checks or sync count", before, after)
			}
		})
	}
}
