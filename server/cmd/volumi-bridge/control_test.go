package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

func TestLiveControl(t *testing.T) {
	for _, mode := range []string{"lookup", "retry", "conflict", "rejected-retry"} {
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			var body []byte
			var receipt drive.Receipt
			var lookups, posts int
			received := make(chan struct{})
			release := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == "POST":
					data, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						w.WriteHeader(500)
						return
					}
					posts++
					if posts == 1 {
						body = data
						var m drive.Mutation
						if err := json.Unmarshal(data, &m); err != nil {
							t.Error(err)
						}
						receipt = drive.Receipt{ID: m.ID, Revision: 2, Digest: fmt.Sprintf("%x", sha256.Sum256(data))}
						close(received)
						select {
						case <-release:
						case <-time.After(3 * time.Second):
							t.Error("test release timed out")
						}
						w.WriteHeader(503)
						return
					}
					if !bytes.Equal(body, data) {
						t.Error("changed retry body")
					}
					if mode == "rejected-retry" {
						w.WriteHeader(507)
						io.WriteString(w, `{"error":"ENOSPC"}`)
						return
					}
					json.NewEncoder(w).Encode(receipt)
				case r.URL.Path == "/v1/status":
					revision := 1
					if mode == "conflict" && posts > 0 {
						revision++
					}
					json.NewEncoder(w).Encode(drive.Status{Revision: uint64(revision)})
				case r.URL.Path == "/v1/mutations/"+receipt.ID:
					lookups++
					if lookups == 1 {
						w.WriteHeader(503)
						return
					}
					if mode == "lookup" {
						json.NewEncoder(w).Encode(receipt)
						return
					}
					w.WriteHeader(404)
				default:
					w.WriteHeader(404)
				}
			}))
			defer upstream.Close()
			client, err := bridge.New(upstream.URL, "workspace", "token")
			if err != nil {
				t.Fatal(err)
			}
			parent, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(parent, 0700); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(parent, "journal")
			if err := client.Open(context.Background(), root, false); err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			h := newHandler("127.0.0.1:8765", "/private", "key", client)
			const base = "http://127.0.0.1:8765/private/"
			control := func(action string, code int, want string) {
				t.Helper()
				req := httptest.NewRequest("POST", base, nil)
				req.Header.Set("X-Volumi-Action", action)
				req.Header.Set("X-Volumi-Control", "key")
				result := httptest.NewRecorder()
				h.ServeHTTP(result, req)
				if result.Code != code || strings.TrimSpace(result.Body.String()) != fmt.Sprintf(`{"state":"%s"}`, want) {
					t.Fatalf("%s -> %d %s", action, result.Code, result.Body)
				}
			}
			for _, url := range []string{base, base + "file"} {
				req := httptest.NewRequest("POST", url, nil)
				if url != base {
					req.Header.Set("X-Volumi-Control", "key")
				}
				req.Header.Set("X-Volumi-Action", "prepare-unmount")
				result := httptest.NewRecorder()
				h.ServeHTTP(result, req)
				if result.Code != 404 {
					t.Fatal("unauthorized control")
				}
			}
			upload := func() int {
				req := httptest.NewRequest("PUT", base+"file", strings.NewReader("synthetic"))
				result := httptest.NewRecorder()
				h.ServeHTTP(result, req)
				return result.Code
			}
			finished := make(chan int, 1)
			go func() { finished <- upload() }()
			select {
			case <-received:
			case <-time.After(3 * time.Second):
				t.Fatal("missing upload")
			}
			control("prepare-unmount", 503, "unavailable")
			close(release)
			if status := <-finished; status < 400 {
				t.Fatalf("uncertain write returned %d", status)
			}
			control("prepare-unmount", 200, "pending")
			if got := upload(); got != 503 {
				t.Fatal("write admitted after prepare")
			}
			control("retry-pending", 503, "unavailable")
			control("resume", 409, "pending")
			expectedPosts := 1
			switch mode {
			case "lookup":
				control("reconcile", 200, "idle")
			case "retry":
				control("reconcile", 409, "pending")
				control("retry-pending", 200, "idle")
				expectedPosts = 2
			case "conflict", "rejected-retry":
				if mode == "conflict" {
					control("reconcile", 409, "conflict")
				} else {
					expectedPosts = 2
				}
				control("retry-pending", 409, "conflict")
				control("prepare-unmount", 200, "conflict")
				control("resume", 409, "conflict")
				if status := upload(); status < 400 {
					t.Fatal("accepted write during conflict")
				}
				if state, err := bridge.Status(root, "workspace"); state != "conflict" || err != nil {
					t.Fatal("lost conflict")
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if posts != expectedPosts {
				t.Fatalf("unexpected POST count %d", posts)
			}
		})
	}
}

func TestConcurrentDAVMutationsSerializeBeforeRevisionLookup(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	storage, err := drive.Open(filepath.Join(parent, "drive"), 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.Close()
	api := httptest.NewServer(storage)
	defer api.Close()
	client, err := bridge.New(api.URL, "fixture", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Open(context.Background(), filepath.Join(parent, "journal"), false); err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	h := newHandler("127.0.0.1:8765", "/private", "key", client)
	const base = "http://127.0.0.1:8765/private/"
	const count = 6
	start := make(chan struct{})
	results := make(chan int, count)
	for i := 0; i < count; i++ {
		go func(index int) {
			<-start
			req := httptest.NewRequest("PUT", fmt.Sprintf("%sfile-%d", base, index), strings.NewReader(fmt.Sprintf("data-%d", index)))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			results <- rec.Code
		}(i)
	}
	close(start)
	for i := 0; i < count; i++ {
		if status := <-results; status != 201 {
			t.Errorf("concurrent PUT status %d", status)
		}
	}
	if rev, err := client.Revision(context.Background()); err != nil || rev != count {
		t.Fatalf("revision=%d error=%v", rev, err)
	}
	if state, err := client.VerifiedState(); err != nil || state != "idle" {
		t.Fatalf("state=%s error=%v", state, err)
	}
	for i := 0; i < count; i++ {
		req := httptest.NewRequest("GET", fmt.Sprintf("%sfile-%d", base, i), nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 || rec.Body.String() != fmt.Sprintf("data-%d", i) {
			t.Fatalf("wrong contents file-%d", i)
		}
	}
}
