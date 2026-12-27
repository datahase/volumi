package nfs3

import (
	"bytes"
	"context"
	"encoding/json"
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

// Real Store and bridge, with the optional dispatch selected on an isolated
// backend. No connection to the test network. Constructor gating is checked
// separately by bridge.TestInspectionScope.
func TestCurrentOneRequest(t *testing.T) {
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
	var fault atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/current" || fault.Load() == 0 {
			store.ServeHTTP(w, r)
			return
		}
		record := httptest.NewRecorder()
		r.Header.Del("Accept-Encoding") // the reply is changed below
		store.ServeHTTP(record, r)
		var reply map[string]any
		if json.Unmarshal(record.Body.Bytes(), &reply) != nil {
			w.WriteHeader(500)
			return
		}
		part := reply["range"].(map[string]any)
		switch fault.Load() {
		case 1:
			part["hash"] = "00"
		case 2:
			delete(part, "eof")
		case 3:
			part["version"] = 999
		case 4:
			part["data"] = nil
		case 5:
			w.WriteHeader(401)
			return
		case 6:
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(reply)
	}))
	defer api.Close()
	c, err := bridge.New(api.URL, "fixture", "test")
	must(err)
	defer c.Close()
	must(c.Open(ctx, filepath.Join(dir, "journal"), false))
	b, root, err := NewDriveBackend(ctx, c)
	must(err)
	b.inspect = true
	data := bytes.Repeat([]byte("abcd"), 18000)
	mutate := func(op drive.Operation) { t.Helper(); must(c.Apply(ctx, store.Status().Revision, op)) }
	mutate(drive.Operation{Kind: "create", Path: "/sample", Mode: 0600, Data: data})
	handle, status := b.Do(ctx, Request{Proc: 3, Handle: root, Name: "sample"})
	if status != 0 {
		t.Fatal(status)
	}
	read := func(off uint64, n uint32, want []byte, eof bool, code uint32) Result {
		t.Helper()
		before := c.CacheStats()
		result, got := b.Do(ctx, Request{Proc: 6, Handle: handle.Handle, Offset: off, Count: n})
		after := c.CacheStats()
		if got != code || after.Requests-before.Requests != 1 || result.EOF != eof || !bytes.Equal(result.Data, want) {
			t.Fatalf("code=%d bytes=%d eof=%v requests=%d", got, len(result.Data), result.EOF, after.Requests-before.Requests)
		}
		if code == 0 && (result.Entry.Size != int64(len(data)) || !bytes.Equal(result.Handle, handle.Handle)) {
			t.Fatal("wrong attributes")
		}
		return result
	}
	cold := read(0, 65536, data[:65536], false, 0)
	cold.Data[0] ^= 1
	before := c.CacheStats()
	read(0, 65536, data[:65536], false, 0)
	after := c.CacheStats()
	if after.Hits != before.Hits+1 || after.ResponseBodyBytes-before.ResponseBodyBytes > 1024 {
		t.Fatal("conditional hit did not suppress payload")
	}
	read(65532, 65536, data[65532:], true, 0)
	read(1, 0, nil, false, 0)
	read(^uint64(0), 1, nil, true, 0)
	for i, code := range []uint32{5, 5, 5, 5, 13, 5} {
		fault.Store(int32(i + 1))
		if i == 3 {
			read(7, 8, nil, false, code)
		} else {
			read(0, 65536, nil, false, code)
		}
	}
	fault.Store(0)
	mutate(drive.Operation{Kind: "write", Path: "/sample", Data: []byte("X")})
	data[0] = 'X'
	read(0, 65536, data[:65536], false, 0)
	mutate(drive.Operation{Kind: "chmod", Path: "/sample", Mode: 0200})
	read(0, 65536, nil, false, 13)
	mutate(drive.Operation{Kind: "create", Path: "/other", Data: []byte("secret")})
	mutate(drive.Operation{Kind: "rename", Path: "/other", To: "/sample"})
	read(0, 65536, nil, false, 70)
}
