package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"volumi.local/server/drive"
)

func privatePath(t *testing.T) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(parent, "journal")
}

func TestJournalRecovery(t *testing.T) {
	for _, scenario := range []string{"lookup", "replay", "conflict", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			root := privatePath(t)
			var mu sync.Mutex
			var body []byte
			var receipt drive.Receipt
			var posts, lookups int
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == "POST":
					posts++
					data, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						w.WriteHeader(500)
						return
					}
					// A repeated change may use the spare room, or it could never settle.
					if (r.Header.Get(drive.AcceptedHeader) == "1") != (posts > 1) {
						t.Error("post", posts, "accepted:", r.Header.Get(drive.AcceptedHeader))
					}
					if posts == 1 {
						if got, err := Status(root, "fixture"); err != nil || got != "pending" {
							t.Error("sent mutation before journal publication")
						}
						body = data
						var m drive.Mutation
						if err := json.Unmarshal(data, &m); err != nil {
							t.Error(err)
						}
						receipt = drive.Receipt{ID: m.ID, Revision: 4, Digest: fmt.Sprintf("%x", sha256.Sum256(data))}
						w.WriteHeader(503)
					} else {
						if !bytes.Equal(body, data) {
							t.Error("replay changed request")
						}
						if scenario == "missing" { // says nothing about the first attempt
							w.WriteHeader(404)
							io.WriteString(w, `{"error":"ENOENT"}`)
							return
						}
						json.NewEncoder(w).Encode(receipt)
					}
				case r.URL.Path == "/v1/status":
					if scenario == "conflict" {
						io.WriteString(w, `{"revision":4}`)
					} else {
						io.WriteString(w, `{"revision":3}`)
					}
				case r.URL.Path == "/v1/mutations/"+receipt.ID:
					lookups++
					if lookups == 1 {
						w.WriteHeader(503)
					} else if scenario == "lookup" {
						json.NewEncoder(w).Encode(receipt)
					} else {
						w.WriteHeader(404)
					}
				default:
					t.Error("unexpected request")
					w.WriteHeader(500)
				}
			}))
			defer api.Close()
			client := func() *Client {
				c, err := New(api.URL, "fixture", "test")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close() })
				return c
			}
			ctx := context.Background()
			c := client()
			if err := c.Open(ctx, root, false); err != nil {
				t.Fatal(err)
			}
			if err := client().Open(ctx, root, false); err == nil {
				t.Fatal("duplicate owner")
			}
			op := drive.Operation{Kind: "create", Path: "/data", Data: []byte("exact bytes")}
			if err := c.Apply(ctx, 3, op); !errors.Is(err, ErrPending) {
				t.Fatalf("expected pending: %v", err)
			}
			if err := c.Apply(ctx, 3, op); !errors.Is(err, ErrPending) {
				t.Fatal("another write passed unresolved request")
			}
			if err := c.Stable(ctx, 3); !errors.Is(err, ErrPending) {
				t.Fatalf("pending barrier: %v", err)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := Status(root, "wrong"); err == nil {
				t.Fatal("wrong workspace opened journal")
			}
			if s, err := Status(root, "fixture"); err != nil || s != "pending" {
				t.Fatalf("state: %s %v", s, err)
			}
			next := client()
			err := next.Open(ctx, root, false)
			wantState, wantPosts := "idle", 1
			switch scenario {
			case "lookup":
				if err != nil {
					t.Fatal(err)
				}
			case "replay":
				if !errors.Is(err, ErrPending) {
					t.Fatalf("default replay: %v", err)
				}
				next.Close()
				if err := client().Open(ctx, root, true); err != nil {
					t.Fatal(err)
				}
				wantPosts = 2
			case "missing":
				next.Close()
				if err := client().Open(ctx, root, true); !errors.Is(err, ErrConflict) {
					t.Fatalf("repeat of a change whose path is gone: %v", err)
				}
				wantState, wantPosts = "conflict", 2
			case "conflict":
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("conflict: %v", err)
				}
				if err := next.Stable(ctx, 4); !errors.Is(err, ErrConflict) {
					t.Fatalf("conflict barrier: %v", err)
				}
				next.Close()
				if err := client().Open(ctx, root, true); !errors.Is(err, ErrConflict) {
					t.Fatal("conflict replayed")
				}
				wantState = "conflict"
			}
			if s, err := Status(root, "fixture"); err != nil || s != wantState {
				t.Fatalf("state: %s %v", s, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if posts != wantPosts {
				t.Fatalf("posts %d, expected %d", posts, wantPosts)
			}
		})
	}
}

func TestCorruptJournalAndUnsafePaths(t *testing.T) {
	root := privatePath(t)
	j, err := openJournal(root, "fixture", "http://127.0.0.1:8888")
	if err != nil {
		t.Fatal(err)
	}
	j.directory.Close()
	if err := os.WriteFile(filepath.Join(root, "request"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := openJournal(root, "fixture", "http://127.0.0.1:8888"); !errors.Is(err, ErrJournal) {
		t.Fatal("accepted corrupt record")
	}
	link := root + "-link"
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if _, err := openJournal(link, "fixture", "http://127.0.0.1:8888"); err == nil {
		t.Fatal("accepted symlink")
	}
}

func TestTransportScope(t *testing.T) {
	for _, endpoint := range []string{"https://10.11.12.13:443", "https://192.168.1.1:443", "https://172.16.1.1:8000", "https://100.64.0.1:9443", "https://127.0.0.1:9443"} {
		client, err := New(endpoint, "fixture", "test")
		if err != nil {
			t.Fatal(err)
		}
		transport := client.http.Transport.(*http.Transport)
		if transport.TLSClientConfig.InsecureSkipVerify || transport.Proxy != nil {
			t.Fatal("unsafe TLS or proxy")
		}
	}
	for _, endpoint := range []string{"http://192.168.1.1:80", "https://100.63.255.255:9443", "https://100.128.0.0:9443", "https://8.8.8.8:443", "https://example.test:443", "https://[::1]:443"} {
		if _, err := New(endpoint, "fixture", "test"); err == nil {
			t.Fatal("accepted endpoint", endpoint)
		}
	}
}

func TestJournalProcessCrash(t *testing.T) {
	if root := os.Getenv("VOLUMI_SYNTHETIC_JOURNAL_CHILD"); root != "" {
		client, err := New(os.Getenv("VOLUMI_SYNTHETIC_JOURNAL_API"), "fixture", "test")
		if err != nil {
			t.Fatal(err)
		}
		if err := client.Open(context.Background(), root, false); err != nil {
			t.Fatal(err)
		}
		err = client.Apply(context.Background(), 3, drive.Operation{Kind: "create", Path: "/file", Data: []byte("atomic\x00bytes")})
		t.Fatalf("child should have been terminated before acknowledgement: %v", err)
	}
	root := privatePath(t)
	received := make(chan drive.Receipt, 1)
	release := make(chan struct{})
	var receipt drive.Receipt
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			data, err := io.ReadAll(r.Body)
			var m drive.Mutation
			if err != nil || json.Unmarshal(data, &m) != nil || len(m.Ops) != 1 || string(m.Ops[0].Data) != "atomic\x00bytes" {
				t.Error("unexpected mutation")
				w.WriteHeader(400)
				return
			}
			received <- drive.Receipt{ID: m.ID, Revision: 4, Digest: fmt.Sprintf("%x", sha256.Sum256(data))}
			<-release
			return
		}
		if r.Method != "GET" || r.URL.Path != "/v1/mutations/"+receipt.ID {
			t.Error("unexpected recovery request")
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(receipt)
	}))
	defer api.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestJournalProcessCrash$")
	cmd.Env = append(os.Environ(), "VOLUMI_SYNTHETIC_JOURNAL_CHILD="+root, "VOLUMI_SYNTHETIC_JOURNAL_API="+api.URL)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	select {
	case receipt = <-received:
	case <-ctx.Done():
		t.Fatal("child failed to reach publication barrier")
	}
	if state, err := Status(root, "fixture"); err != nil || state != "pending" {
		t.Fatalf("missing pending record: %q %v", state, err)
	}
	if _, err := openJournal(root, "fixture", "http://127.0.0.1:8888"); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("writer lock failed: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if !errors.As(cmd.Wait(), &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatal("expected child SIGKILL")
	}
	client, err := New(api.URL, "fixture", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Open(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	if state, err := Status(root, "fixture"); err != nil || state != "idle" {
		t.Fatalf("failed to resolve receipt: %q %v", state, err)
	}
}

func TestPendingEndpointBinding(t *testing.T) {
	for _, test := range []struct{ name, endpoint, workspace string }{
		{"moved", "http://127.0.0.1:1", "fixture"},
		{"legacy-unbound", "", "fixture"},
		{"wrong-workspace", "same", "other"},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("contacted upstream despite unbound or mismatched record")
				w.WriteHeader(503)
			}))
			defer api.Close()
			root := privatePath(t)
			j, err := openJournal(root, "fixture", api.URL)
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(drive.Mutation{ID: "0123456789abcdef0123456789abcdef", ExpectedRevision: 7, Ops: []drive.Operation{{Kind: "create", Path: "/pending", Data: []byte("private")}}})
			if err != nil {
				t.Fatal(err)
			}
			endpoint := test.endpoint
			if endpoint == "same" {
				endpoint = api.URL
			}
			if err := j.publish(record{Workspace: "fixture", Endpoint: endpoint, State: "pending", Body: body}); err != nil {
				t.Fatal(err)
			}
			if err := j.directory.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "request")
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if state, err := Status(root, "fixture"); err != nil || state != "pending" {
				t.Fatalf("unavailable status %q, %v", state, err)
			}
			for _, retry := range []bool{false, true} {
				c, err := New(api.URL, test.workspace, "synthetic")
				if err != nil {
					t.Fatal(err)
				}
				err = c.Open(context.Background(), root, retry)
				c.Close()
				if !errors.Is(err, ErrJournal) {
					t.Fatalf("expected identity rejection, got %v", err)
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(after, original) {
					t.Fatal("pending request changed after rejection")
				}
			}
		})
	}
}

func TestIdleCommitPreflight(t *testing.T) {
	root := privatePath(t)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/stable" {
			t.Errorf("unexpected %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"revision":1,"inode":3,"fileStable":true}`)
	}))
	defer api.Close()
	c, err := New(api.URL, "fixture", "token")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err = c.Open(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	before := c.CacheStats()
	if err = c.PrepareCommit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = c.CommitFile(ctx, 1, 3); err != nil {
		t.Fatal(err)
	}
	after := c.CacheStats()
	if after.JournalDirSyncs-before.JournalDirSyncs != 2 || after.JournalChecks-before.JournalChecks != 3 {
		t.Fatal(after)
	}
	if err = os.WriteFile(filepath.Join(root, "request"), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(c.PrepareCommit(ctx), ErrJournal) || !errors.Is(c.CommitFile(ctx, 1, 3), ErrJournal) {
		t.Fatal("damaged idle record was accepted")
	}
}
