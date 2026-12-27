package bridge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"volumi.local/server/drive"
)

func TestStableDrive(t *testing.T) {
	ctx := context.Background()
	root := privatePath(t)
	s, err := drive.Open(filepath.Join(t.TempDir(), "store"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	api := httptest.NewServer(s)
	defer api.Close()
	c, err := New(api.URL, "synthetic", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Stable(ctx, 0); !errors.Is(err, ErrJournal) {
		t.Fatal(err)
	}
	if err := c.Open(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	if err := c.Stable(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/x", Data: []byte("abc")}); err != nil {
		t.Fatal(err)
	}
	if err := c.Stable(ctx, 0); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Open(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	if err := c.Stable(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if status, err := c.Capacity(ctx); err != nil || status != s.Status() {
		t.Fatalf("capacity %+v: %v", status, err)
	}
}

func TestCapacityRejectsInvalidFields(t *testing.T) {
	for _, body := range []string{
		`{"used":0,"quota":3}`, `{"revision":0,"quota":3}`, `{"revision":0,"used":0}`,
		`{"revision":0,"used":0,"quota":0}`, `{"revision":0,"used":-1,"quota":3}`, `{"revision":0,"used":4,"quota":3}`,
	} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		c, err := New(api.URL, "synthetic", "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Capacity(context.Background()); !errors.Is(err, ErrUpstream) {
			t.Fatalf("%s: %v", body, err)
		}
		c.Close()
		api.Close()
	}
}

func TestStableDetectsJournalChangeDuringRequest(t *testing.T) {
	root := privatePath(t)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := os.WriteFile(filepath.Join(root, "request"), []byte("corrupt"), 0600); err != nil {
			t.Error(err)
		}
		io.WriteString(w, `{"revision":0,"stable":true}`)
	}))
	defer api.Close()
	c, err := New(api.URL, "synthetic", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	if err := c.Open(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	if err := c.Stable(ctx, 0); !errors.Is(err, ErrJournal) {
		t.Fatal(err)
	}
}

func TestStableRequiresExactEvidence(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{200, `{"stable":true}`}, {200, `{"revision":0}`}, {200, `{"revision":1,"stable":true}`},
		{202, `{"revision":0,"stable":true}`}, {503, `{"revision":0,"stable":true}`},
	} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.RequestURI() != "/v1/stable?revision=0" || r.Header.Get("Authorization") != "Bearer test" || r.Header.Get("X-Volumi-Workspace") != "synthetic" {
				t.Error("bad barrier request")
			}
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		}))
		c, err := New(api.URL, "synthetic", "test")
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		if err := c.Open(ctx, privatePath(t), false); err != nil {
			t.Fatal(err)
		}
		if err := c.Stable(ctx, 0); !errors.Is(err, ErrUpstream) {
			t.Fatalf("%+v: %v", tc, err)
		}
		c.Close()
		api.Close()
	}
}

func TestStablePendingRestart(t *testing.T) {
	ctx := context.Background()
	root := privatePath(t)
	s, err := drive.Open(filepath.Join(t.TempDir(), "store"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var reject atomic.Bool
	reject.Store(true)
	var posts atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			posts.Add(1)
		}
		if r.URL.Path == "/v1/stable" && reject.Load() {
			s.ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(503)
			return
		}
		s.ServeHTTP(w, r)
	}))
	defer api.Close()
	c, err := New(api.URL, "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err = c.Open(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	op := drive.Operation{Kind: "create", Path: "/new", Data: []byte("retained")}
	if err = c.ApplyStable(ctx, 0, op); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	state, id, err := PendingID(root, "test")
	if err != nil || state != "pending" || len(id) != 32 {
		t.Fatal(state, err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	if err = c.Open(ctx, root, false); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	if err = c.RetryID(ctx, "wrong"); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	if err = c.Apply(ctx, 1, op); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	reject.Store(false)
	if err = c.RetryID(ctx, id); err != nil {
		t.Fatal(err)
	}
	if state, err = c.VerifiedState(); err != nil || state != "idle" || posts.Load() != 1 || s.Status().Revision != 1 {
		t.Fatal(state, err, posts.Load())
	}
	e, err := c.Stat(ctx, "/new")
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Read(ctx, e, 0, 8)
	if err != nil || string(b) != "retained" || e.Size != 8 {
		t.Fatal(err, e)
	}
}

func TestStableSupersededRetainsExactMutation(t *testing.T) {
	for _, scenario := range []string{"advanced", "missing-receipt", "ambiguous-409", "stale-without-advance"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			root := privatePath(t)
			s, err := drive.Open(filepath.Join(t.TempDir(), "store"), 8<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var posts, barriers atomic.Int32
			var recoverNow, inspecting atomic.Bool
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					posts.Add(1)
				}
				if r.URL.Path == "/v1/stable" {
					barriers.Add(1)
					want := "revision=1"
					if inspecting.Load() {
						want = "revision=2"
					}
					if r.URL.RawQuery != want {
						t.Error("changed barrier", r.URL.RawQuery)
					}
					if !recoverNow.Load() {
						w.WriteHeader(503)
						return
					}
					switch scenario {
					case "ambiguous-409":
						w.WriteHeader(409)
						io.WriteString(w, `{"error":"other"}`)
						return
					case "stale-without-advance":
						w.WriteHeader(409)
						io.WriteString(w, `{"error":"ESTALE"}`)
						return
					}
				}
				if scenario == "missing-receipt" && recoverNow.Load() {
					if r.URL.Path == "/v1/status" {
						io.WriteString(w, `{"revision":0}`)
						return
					}
					if r.Method == "GET" {
						w.WriteHeader(404)
						return
					}
				}
				s.ServeHTTP(w, r)
			}))
			defer api.Close()
			c, err := New(api.URL, "test", "test")
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err = c.Open(ctx, root, false); err != nil {
				t.Fatal(err)
			}
			op := drive.Operation{Kind: "create", Path: "/file", Data: []byte("original")}
			if err = c.ApplyStable(ctx, 0, op); !errors.Is(err, ErrPending) || errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
			before, err := readRecord(root, "test")
			if err != nil || !before.ReceiptSeen || !before.RequireSync || before.State != "pending" {
				t.Fatal(err, before.State)
			}
			_, id, err := PendingID(root, "test")
			if err != nil {
				t.Fatal(err)
			}
			if err = c.Close(); err != nil {
				t.Fatal(err)
			}
			if scenario == "advanced" {
				other, err := New(api.URL, "test", "test")
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				if err = other.Open(ctx, privatePath(t), false); err != nil {
					t.Fatal(err)
				}
				if err = other.Apply(ctx, 1, drive.Operation{Kind: "replace", Path: "/file", Data: []byte("later")}); err != nil {
					t.Fatal(err)
				}
			}
			initialPosts := posts.Load()
			recoverNow.Store(true)
			expected, reason := "conflict", ErrConflict
			if scenario == "ambiguous-409" || scenario == "stale-without-advance" {
				expected, reason = "pending", ErrPending
			}
			for i := 0; i < 2; i++ {
				if err = c.Open(ctx, root, true); !errors.Is(err, reason) || errors.Is(err, ErrConflict) != (reason == ErrConflict) {
					t.Fatal(err)
				}
				if err = c.RetryID(ctx, id); !errors.Is(err, reason) {
					t.Fatal(err)
				}
				if err = c.Apply(ctx, 1, op); !errors.Is(err, reason) {
					t.Fatal(err)
				}
				if err = c.Close(); err != nil {
					t.Fatal(err)
				}
				after, err := readRecord(root, "test")
				if err != nil || after.State != expected || !after.ReceiptSeen || !after.RequireSync || string(before.Body) != string(after.Body) || before.Endpoint != after.Endpoint {
					t.Fatal(err, after.State)
				}
			}
			if posts.Load() != initialPosts {
				t.Fatal("unexpected replay")
			}
			if scenario == "advanced" {
				if err := c.Open(ctx, root, false); !errors.Is(err, ErrConflict) {
					t.Fatal(err)
				}
				if _, err := c.CheckRetainedConflict(ctx, "wrong"); !errors.Is(err, ErrConflict) {
					t.Fatal(err)
				}
				if barriers.Load() != 2 {
					t.Fatal("original receipt barrier count", barriers.Load())
				}
				inspecting.Store(true)
				rev, err := c.CheckRetainedConflict(ctx, id)
				if err != nil || rev != 2 {
					t.Fatal(rev, err)
				}
				if state, got, err := PendingID(root, "test"); err != nil || state != "conflict" || got != id || posts.Load() != initialPosts {
					t.Fatal(state, got, err)
				}
				e, err := c.Stat(ctx, "/file")
				if err != nil {
					t.Fatal(err)
				}
				b, err := c.Read(ctx, e, 0, 5)
				if err != nil || e.Size != 5 || string(b) != "later" || s.Status().Revision != 2 || barriers.Load() != 3 {
					t.Fatal(err, e.Size, barriers.Load())
				}
			}
		})
	}
}

func TestCommitFileRequiresPinnedScope(t *testing.T) {
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{`{"revision":4,"stable":true}`, false},
		{`{"revision":4,"fileStable":true}`, false},
		{`{"revision":3,"fileStable":true,"inode":7}`, false},
		{`{"revision":4,"fileStable":true,"inode":8}`, false},
		{`{"revision":4,"fileStable":false,"inode":7}`, false},
		{`{"revision":4,"fileStable":true,"inode":7}`, true},
	} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.RequestURI() != "/v1/stable?revision=4&inode=7" {
				t.Error("wrong commit scope")
			}
			io.WriteString(w, tc.body)
		}))
		c, err := New(api.URL, "synthetic", "test")
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		if err = c.Open(ctx, privatePath(t), false); err != nil {
			t.Fatal(err)
		}
		err = c.CommitFile(ctx, 4, 7)
		c.Close()
		api.Close()
		if tc.ok && err != nil || !tc.ok && !errors.Is(err, ErrUpstream) {
			t.Fatalf("%s: %v", tc.body, err)
		}
	}
}
