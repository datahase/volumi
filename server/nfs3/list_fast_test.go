package nfs3

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

func TestInspectedListAndUnchecked(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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
	var lock sync.Mutex
	var routes []string
	var inject string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		route := r.URL.Path
		if route == "/v1/list" && r.URL.Query().Has("revision") {
			route += "@" + r.URL.Query().Get("revision")
		}
		routes = append(routes, route)
		body := inject
		lock.Unlock()
		if r.URL.Path == "/v1/list" && body != "" {
			if body == "stale" {
				r.URL.RawQuery = "path=%2F&revision=0"
			} else {
				io.WriteString(w, body)
				return
			}
		}
		if r.URL.Path == "/v1/inspect" && body == "child" {
			io.WriteString(w, `{"revision":1,"matched":true,"found":true,"entry":{"path":"/","inode":2,"kind":"dir","links":2},"child":{"path":"/wrong","inode":3,"kind":"file","links":1}}`)
			return
		}
		store.ServeHTTP(w, r)
	}))
	defer api.Close()
	client, err := bridge.New(api.URL, "fixture", "synthetic")
	must(err)
	defer client.Close()
	must(client.Open(ctx, filepath.Join(dir, "journal"), false))
	b, root, err := NewDriveBackend(ctx, client)
	must(err)
	call := func(q Request, status uint32, reply string, want ...string) Result {
		t.Helper()
		lock.Lock()
		routes = nil
		inject = reply
		lock.Unlock()
		result, got := b.Do(ctx, q)
		lock.Lock()
		defer lock.Unlock()
		if got != status || !reflect.DeepEqual(routes, want) {
			t.Fatalf("status %d routes %v wanted %d %v", got, routes, status, want)
		}
		return result
	}
	const inspect = "/v1/inspect"
	list := Request{Proc: 16, Handle: root}
	b.inspect = true
	if got := call(list, 0, "", inspect, "/v1/list@0"); len(got.Entries) != 0 {
		t.Fatal("unexpected entries")
	}
	must(client.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/file", Mode: 0600, Data: []byte("abc")}))
	got := call(list, 0, "", inspect, "/v1/list@1")
	if len(got.Entries) != 1 || got.Entries[0].Path != "/file" || got.Entries[0].Version != 1 {
		t.Fatal(got)
	}
	open := Request{Proc: 8, Handle: root, Name: "file", Unchecked: true}
	prior := call(open, 0, "", inspect)
	if prior.Entry.Inode != got.Entries[0].Inode || prior.Entry.Size != 3 || store.Status().Revision != 1 {
		t.Fatal(prior)
	}
	call(open, 5, "child", inspect)
	for _, body := range []string{`{}`, `{"entries":[]}`, `{"revision":1}`, `{"revision":1,"entries":null}`, `{"revision":1,"entries":[{}]}`, `{"revision":0,"revision":1,"entries":[]}`} {
		if bad := call(list, 5, body, inspect, "/v1/list@1"); len(bad.Entries) != 0 {
			t.Fatal(bad)
		}
	}
	for _, body := range []string{"stale", `{"revision":2,"entries":[]}`} {
		call(list, 10003, body, inspect, "/v1/list@1")
	}
	b.inspect = false
	call(open, 0, "", "/v1/status", "/v1/stat", "/v1/stat", "/v1/status")
	call(list, 0, "", "/v1/status", "/v1/stat", "/v1/list", "/v1/status")
	b.inspect = true
	zero := uint64(0)
	open.Size = &zero
	truncated := call(open, 0, "", inspect, "/v1/mutations")
	if truncated.Entry.Inode != prior.Entry.Inode || truncated.Entry.Size != 0 || store.Status().Revision != 2 {
		t.Fatal(truncated)
	}
}
