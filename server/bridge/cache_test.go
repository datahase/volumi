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
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"volumi.local/server/drive"
)

func TestCacheHighLow(t *testing.T) {
	c := new(Client)
	q := &c.cache
	b := make([]byte, 1<<20)
	for i := 0; i < 16; i++ {
		b[0] = byte(i)
		q.put(cleanKey{offset: int64(i)}, b)
	}
	if q.lookup(cleanKey{})[0] != 0 {
		t.Fatal("aliased cache")
	}
	q.put(cleanKey{offset: 16}, b)
	s := c.CacheStats()
	if s.PeakBytes != 16<<20 || s.CleanBytes != 12<<20 || s.LastTrimBytes != 12<<20 || s.Entries != 12 || s.Evictions != 5 || q.lookup(cleanKey{}) == nil || q.lookup(cleanKey{offset: 1}) != nil {
		t.Fatal(s)
	}
	t.Logf("clean LRU %+v", s)
	c = new(Client)
	for i := 0; i <= 4096; i++ {
		c.cache.put(cleanKey{offset: int64(i)}, []byte{0})
	}
	if s = c.CacheStats(); s.Entries != 3072 || s.CleanBytes != 3072 || s.Evictions != 1025 {
		t.Fatal(s)
	}
}

func TestCacheConcurrentAndStale(t *testing.T) {
	ctx := context.Background()
	store, err := drive.Open(filepath.Join(t.TempDir(), "server"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	api := httptest.NewServer(store)
	defer api.Close()
	c, err := New(api.URL, "test", "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err = c.Open(ctx, privatePath(t), false); err != nil {
		t.Fatal(err)
	}
	apply := func(v uint64, op drive.Operation) {
		if err := c.Apply(ctx, v, op); err != nil {
			t.Fatal(err)
		}
	}
	apply(0, drive.Operation{Kind: "create", Path: "/file", Data: []byte("before")})
	e, err := c.StatAtRevision(ctx, "/file", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.StatAtRevision(ctx, "/file", 0); err == nil {
		t.Fatal("stale stat")
	}
	read := func() {
		b, err := c.Read(ctx, e, 1, 3)
		if err != nil || string(b) != "efo" {
			t.Errorf("%q %v", b, err)
			return
		}
		b[0] = 0
	}
	read()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); read() }()
	}
	wg.Wait()
	if s := c.CacheStats(); s.Hits != 16 || s.Misses != 1 || s.CleanBytes != 3 {
		t.Fatal(s)
	}
	apply(1, drive.Operation{Kind: "write", Path: e.Path, Data: []byte("change")})
	if b, err := c.Read(ctx, e, 1, 3); b != nil || !errors.Is(err, ErrConflict) {
		t.Fatalf("stale %q %v", b, err)
	}
	e, err = c.Stat(ctx, e.Path)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := c.Read(ctx, e, 1, 3); err != nil || string(b) != "han" {
		t.Fatalf("updated %q %v", b, err)
	}
	apply(2, drive.Operation{Kind: "chmod", Path: e.Path, Mode: 0200})
	if b, err := c.Read(ctx, e, 1, 3); b != nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("permission %q %v", b, err)
	}
}

func TestCacheErrorsAndAccounting(t *testing.T) {
	item := drive.Entry{Inode: 3, Version: 9, Path: "/test", Kind: "file", Mode: 0600, Size: 3, Hash: fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))}
	var sent, received atomic.Uint64
	var reads atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		sent.Add(uint64(len(buf)))
		var result any = item
		if r.URL.Path == "/v1/read" {
			data := []byte("abc")
			if reads.Add(1) == 1 {
				data = []byte("bad")
			}
			result = drive.Range{Data: data, Hash: item.Hash, Version: 9, EOF: true}
		}
		raw, _ := json.Marshal(result)
		received.Add(uint64(len(raw)))
		w.Write(raw)
	}))
	defer api.Close()
	c, err := New(api.URL, "test", "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	if err = c.request(ctx, "POST", "probe", []byte("{}"), &drive.Entry{}); err != nil {
		t.Fatal(err)
	}
	if b, err := c.Read(ctx, item, 0, 3); err == nil || b != nil || c.CacheStats().Entries != 0 {
		t.Fatal("corrupt admission")
	}
	for i := 0; i < 2; i++ {
		if b, err := c.Read(ctx, item, 0, 3); err != nil || !bytes.Equal(b, []byte("abc")) {
			t.Fatal(b, err)
		}
	}
	s := c.CacheStats()
	if reads.Load() != 2 || s.Hits != 1 || s.Requests != 4 || s.RequestBodyBytes != 2 || s.RequestBodyBytes != sent.Load() || s.ResponseBodyBytes != received.Load() {
		t.Fatal(s)
	}
}

func TestCachePressurePreservesPending(t *testing.T) {
	ctx := context.Background()
	root := privatePath(t)
	store, err := drive.Open(filepath.Join(t.TempDir(), "server"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var fail atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() && r.URL.Path == "/v1/stable" {
			w.WriteHeader(503)
			return
		}
		store.ServeHTTP(w, r)
	}))
	defer api.Close()
	c, err := New(api.URL, "test", "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err = c.Open(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("x"), 64<<10)
	if err = c.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/x", Data: data}); err != nil {
		t.Fatal(err)
	}
	e, err := c.Stat(ctx, "/x")
	if err != nil {
		t.Fatal(err)
	}
	read := func() uint64 {
		before := c.CacheStats()
		got, err := c.Read(ctx, e, 0, len(data))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatal("invalid bytes", err)
		}
		return c.CacheStats().ResponseBodyBytes - before.ResponseBodyBytes
	}
	cold, warm := read(), read()
	if warm >= cold {
		t.Fatalf("warm %d cold %d", warm, cold)
	}
	t.Logf("64 KiB range response bodies cold=%d warm=%d bytes", cold, warm)
	fail.Store(true)
	if err = c.ApplyStable(ctx, 1, drive.Operation{Kind: "create", Path: "/pending", Data: []byte("pending")}); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	before, err := readRecord(root, "test")
	if err != nil || before.State != "pending" || !before.RequireSync || len(before.Body) == 0 {
		t.Fatal(err)
	}
	for i := 0; i < 17; i++ {
		c.cache.put(cleanKey{offset: int64(i)}, make([]byte, 1<<20))
	}
	after, err := readRecord(root, "test")
	if err != nil || c.CacheStats().Evictions == 0 || !after.RequireSync || after.State != "pending" || !bytes.Equal(before.Body, after.Body) {
		t.Fatal("lost pending mutation", err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	fail.Store(false)
	if err = c.Open(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	if err = c.Stable(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if store.Status().Revision != 2 {
		t.Fatal("duplicate publication")
	}
}
