package nfs3

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

func TestExclusiveView(t *testing.T) {
	ctx := context.Background()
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
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Get("X-Volumi-Hold")) != 64 {
			t.Error("missing hold")
			w.WriteHeader(403)
			return
		}
		switch r.URL.Path {
		case "/v1/hold":
			fmt.Fprint(w, `{"held":true,"revision":0}`)
		case "/v1/release":
			fmt.Fprint(w, `{"released":true}`)
		default:
			store.ServeHTTP(w, r)
		}
	}))
	defer api.Close()
	c, err := bridge.New(api.URL, "fixture", "device")
	must(err)
	defer c.Close()
	must(c.Open(ctx, filepath.Join(dir, "journal"), false))
	_, err = c.AcquireHold(ctx)
	must(err)
	b, root, err := NewDriveBackend(ctx, c)
	must(err)
	call := func(r Request, status uint32, requests int) Result {
		t.Helper()
		before := c.CacheStats().Requests
		out, got := b.Do(ctx, r)
		n := int(c.CacheStats().Requests - before)
		if got != status || requests >= 0 && n != requests {
			t.Fatalf("proc=%d status=%d requests=%d expected %d/%d", r.Proc, got, n, status, requests)
		}
		return out
	}
	lookup := Request{Proc: 3, Handle: root, Name: "sample"}
	call(lookup, 2, 0)
	file := call(Request{Proc: 8, Handle: root, Name: "sample"}, 0, 1)
	call(lookup, 0, 0)
	call(Request{Proc: 18, Handle: root}, 0, 0)
	for _, data := range [][]byte{[]byte("one"), []byte("two")} {
		call(Request{Proc: 7, Handle: file.Handle, Data: data, Count: 3}, 0, 1)
		call(Request{Proc: 21, Handle: file.Handle}, 0, 1)
		for _, n := range []int{1, 0} {
			out := call(Request{Proc: 6, Handle: file.Handle, Count: 6}, 0, n)
			if !bytes.Equal(out.Data, data) || !out.EOF || out.Entry.Size != 3 {
				t.Fatal("stale range")
			}
			out.Data[0] = 0
		}
	}
	call(Request{Proc: 14, Handle: root, Other: root, Name: "sample", NewName: "renamed"}, 0, -1)
	call(lookup, 2, 1)
	lookup.Name = "renamed"
	moved := call(lookup, 0, 0)
	if moved.Entry.Inode != file.Entry.Inode {
		t.Fatal("renamed identity")
	}
	must(c.ReleaseHold(ctx))
}
