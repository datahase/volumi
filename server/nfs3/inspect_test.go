package nfs3

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// Real Store and bridge, with the optional dispatch selected on an isolated
// backend. No connection to the test network. Constructor gating is checked
// separately by bridge.TestInspectionScope.
func TestInspectionRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(err)
	must(os.Chmod(dir, 0700))
	store, err := drive.Open(filepath.Join(dir, "store"), 8<<20)
	must(err)
	defer store.Close()
	var mu sync.Mutex
	var routes []string
	var injected string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		route := r.URL.Path
		if route == "/v1/stable" && !r.URL.Query().Has("inode") {
			route += "+whole"
		}
		if r.URL.Query().Has("revision") && route == "/v1/stat" {
			route += "+revision"
		}
		if route == "/v1/mutations" && r.URL.Query().Get("post") == "1" {
			route += "+post"
		}
		if strings.HasPrefix(route, "/v1/mutations/") {
			route = "/v1/mutations/receipt"
		}
		routes = append(routes, route)
		failure := injected
		mu.Unlock()
		if route == "/v1/mutations+post" {
			switch failure {
			case "legacy":
				r.URL.RawQuery = ""
			case "lost":
				rec := httptest.NewRecorder()
				store.ServeHTTP(rec, r)
				if rec.Code != 200 {
					t.Errorf("lost receipt injection got %d", rec.Code)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		if route == "/v1/stable" && failure != "" {
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(failure))
			return
		}
		store.ServeHTTP(w, r)
	}))
	defer api.Close()
	c, err := bridge.New(api.URL, "fixture", "synthetic")
	must(err)
	defer c.Close()
	must(c.Open(ctx, filepath.Join(dir, "journal"), false))
	b, root, err := NewDriveBackend(ctx, c)
	must(err)
	if b.inspect {
		t.Fatal("ordinary clients must not opt in")
	}
	call := func(r Request, want uint32, expected ...string) Result {
		t.Helper()
		mu.Lock()
		routes = nil
		mu.Unlock()
		result, status := b.Do(ctx, r)
		mu.Lock()
		defer mu.Unlock()
		if status != want || !reflect.DeepEqual(routes, expected) {
			t.Fatalf("proc %d status=%d calls=%v, want %d %v", r.Proc, status, routes, want, expected)
		}
		return result
	}
	const inspect = "/v1/inspect"
	const mutate = "/v1/mutations"
	const post = "/v1/stat+revision"
	call(Request{Proc: 8, Name: "control", Handle: root}, 0, "/v1/status", "/v1/stat", "/v1/stat", mutate, post)
	b.inspect = true
	file := call(Request{Proc: 8, Name: "file", Handle: root, Exclusive: []byte("12345678")}, 0, inspect, mutate+"+post")
	dup := call(Request{Proc: 8, Name: "file", Handle: root, Exclusive: []byte("12345678")}, 0, inspect)
	if dup.Entry.Inode != file.Entry.Inode {
		t.Fatal("duplicate create changed inode")
	}
	call(Request{Proc: 8, Name: "file", Handle: root}, 17, inspect)
	call(Request{Proc: 8, Name: "../bad", Handle: root}, 22)
	call(Request{Proc: 8, Name: "bad", Handle: file.Handle}, 20, inspect)
	mode := uint32(0400)
	call(Request{Proc: 2, Handle: file.Handle, Mode: &mode}, 0, inspect, mutate+"+post")
	write := Request{Proc: 7, Handle: file.Handle, Data: []byte("x"), Count: 1}
	call(write, 0, inspect, mutate+"+post")
	call(write, 13, inspect)
	commit := Request{Proc: 21, Handle: file.Handle}
	const stable = "/v1/stable"
	if got := call(commit, 0, stable); !got.Synced || got.Entry.Mode != mode || got.Entry.Size != 1 {
		t.Fatal("missing exact barrier", got)
	}
	// A rejected hint must re-resolve the handle and perform a new barrier.
	must(c.Apply(ctx, store.Status().Revision, drive.Operation{Kind: "chmod", Path: "/file", Mode: 0600}))
	if got := call(commit, 0, stable, inspect, stable); !got.Synced || got.Entry.Mode != 0600 {
		t.Fatal("stale attributes or no barrier", got)
	}
	stableWrite := write
	stableWrite.Stability = 2
	if got := call(stableWrite, 0, inspect, mutate+"+post"); !got.Synced || got.Entry.Inode != file.Entry.Inode {
		t.Fatal("stable post", got)
	}
	for _, failure := range []string{"legacy", "lost"} {
		mu.Lock()
		injected = failure
		mu.Unlock()
		expected := []string{inspect, mutate + "+post"}
		if failure == "lost" {
			expected = append(expected, mutate+"/receipt")
		}
		revision := store.Status().Revision
		got := call(write, 0, append(expected, post)...)
		if got.Entry.Version != revision+1 || got.Entry.Inode != file.Entry.Inode || store.Status().Revision != revision+1 {
			t.Fatal(failure, got)
		}
	}
	mu.Lock()
	injected = ""
	mu.Unlock()
	call(write, 0, inspect, mutate+"+post")
	mu.Lock()
	injected = `{"error":"EIO"}`
	mu.Unlock()
	if call(commit, 5, stable).Synced || b.fence == 0 {
		t.Fatal("unexpected 409 bypassed fence")
	}
	call(write, 5, inspect)
	mu.Lock()
	injected = ""
	mu.Unlock()
	if !call(commit, 0, inspect, stable+"+whole").Synced || b.fence != 0 {
		t.Fatal("recovery barrier")
	}
	// A forged stale reply at the same revision cannot make a retry succeed.
	mu.Lock()
	injected = `{"error":"ESTALE"}`
	mu.Unlock()
	if call(commit, 5, stable, inspect).Synced || b.fence == 0 {
		t.Fatal("accepted inconsistent revision")
	}
	mu.Lock()
	injected = ""
	mu.Unlock()
	if !call(commit, 0, inspect, stable+"+whole").Synced || b.fence != 0 {
		t.Fatal("second recovery barrier")
	}
	hidden := call(Request{Proc: 9, Handle: root, Name: "hidden", Mode: &mode}, 0, inspect, mutate+"+post")
	call(Request{Proc: 8, Handle: hidden.Handle, Name: "child"}, 13, inspect)
	call(write, 0, inspect, mutate+"+post")
	must(c.Apply(ctx, store.Status().Revision, drive.Operation{Kind: "rename", Path: "/file", To: "/moved"}))
	must(c.Apply(ctx, store.Status().Revision, drive.Operation{Kind: "create", Path: "/file"}))
	if got := call(commit, 0, stable, inspect, "/v1/status", "/v1/list", post, stable); !got.Synced || got.Entry.Inode != file.Entry.Inode || got.Entry.Path != "/moved" {
		t.Fatal("wrong rediscovered inode", got)
	}
	call(Request{Proc: 2, Handle: file.Handle, Mode: &mode}, 0, inspect, mutate+"+post")
	replacement, err := c.Stat(ctx, "/file")
	must(err)
	if replacement.Inode == file.Entry.Inode || replacement.Mode == mode {
		t.Fatal("stale handle changed replacement")
	}
}
