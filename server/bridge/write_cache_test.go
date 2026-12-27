package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"volumi.local/server/drive"
)

func TestAcknowledgedImageAdmission(t *testing.T) {
	data := []byte("complete")
	before := drive.Entry{Inode: 3, Version: 1, Kind: "file", Path: "/sample", Links: 1, Mode: 0600}
	after := before
	after.Version, after.Size, after.Hash = 3, int64(len(data)), fmt.Sprintf("%x", sha256.Sum256(data))
	c := new(Client)
	for label, mutate := range map[string]func(*drive.Entry){
		"wrong inode":   func(e *drive.Entry) { e.Inode++ },
		"wrong path":    func(e *drive.Entry) { e.Path += ".bak" },
		"wrong version": func(e *drive.Entry) { e.Version++ },
		"wrong hash":    func(e *drive.Entry) { e.Hash = fmt.Sprintf("%x", sha256.Sum256([]byte("tampered"))) },
		"no read":       func(e *drive.Entry) { e.Mode = 0200 },
		"partial write": func(e *drive.Entry) { e.Size++ },
		"directory":     func(e *drive.Entry) { e.Kind = "dir" },
	} {
		post := after
		mutate(&post)
		c.rememberFullWrite(2, before, post, data)
		if c.CacheStats().Entries != 0 {
			t.Fatal(label)
		}
	}
	c.rememberFullWrite(2, before, after, data)
	key, _ := keyFor(after, 0, len(data))
	data[0] ^= 1
	if got := c.cache.lookup(key); string(got) != "complete" {
		t.Fatal("missing or aliased data")
	}
}

func TestWriteThroughConditionalReads(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	store, err := drive.Open(filepath.Join(t.TempDir(), "store"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var failBarrier atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/stable" && failBarrier.Load() {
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
	if err := c.Open(ctx, privatePath(t), false); err != nil {
		t.Fatal(err)
	}
	const path = "/image"
	e, err := c.ApplyWithPost(ctx, 0, drive.Operation{Kind: "create", Path: path, Mode: 0600}, false)
	if err != nil || e.Inode < 3 {
		t.Fatal(e, err)
	}
	data := bytes.Repeat([]byte("abcdefg"), 8192)
	op := drive.Operation{Kind: "write", Path: path, Data: bytes.Clone(data)}
	e, err = c.ApplyWriteWithPost(ctx, 1, e, op, true)
	if err != nil || e.Version != 2 {
		t.Fatal(e, err)
	}
	op.Data[0] ^= 1
	for _, tc := range []struct{ off, n int }{{0, 65536}, {1300, 16000}, {50000, 16000}} {
		s := c.CacheStats()
		end := min(len(data), tc.off+tc.n)
		item, part, eof, err := c.ReadCurrent(ctx, path, e.Inode, uint64(tc.off), uint32(tc.n))
		now := c.CacheStats()
		if err != nil || item == nil || item.Version != 2 || item.Size != int64(len(data)) ||
			eof != (end == len(data)) || !bytes.Equal(part, data[tc.off:end]) ||
			now.Hits != s.Hits+1 || now.Requests != s.Requests+1 || now.ResponseBodyBytes-s.ResponseBodyBytes > 1024 ||
			now.Entries != 1 || now.CleanBytes != len(data) {
			t.Fatalf("offset=%d len=%d eof=%v stats=%+v err=%v", tc.off, len(part), eof, now, err)
		}
		part[0] ^= 1
	}
	// A partial overwrite cannot be admitted as a complete image. The old
	// hint must result in a fresh authenticated response for version 3.
	op.Data = []byte("z")
	e, err = c.ApplyWriteWithPost(ctx, 2, e, op, false)
	if err != nil || e.Version != 3 || c.CacheStats().Entries != 1 {
		t.Fatal(err, c.CacheStats())
	}
	data[0] = 'z'
	got, part, eof, err := c.ReadCurrent(ctx, path, e.Inode, 0, 65536)
	if err != nil || got == nil || got.Version != 3 || !eof || !bytes.Equal(part, data) || c.CacheStats().Misses != 1 {
		t.Fatal(err, c.CacheStats())
	}
	if err = c.Apply(ctx, 3, drive.Operation{Kind: "chmod", Path: path, Mode: 0200}); err != nil {
		t.Fatal(err)
	}
	if _, b, _, err := c.ReadCurrent(ctx, path, e.Inode, 0, 65536); !errors.Is(err, os.ErrPermission) || b != nil {
		t.Fatal("permission recheck", err)
	}
	if err = c.Apply(ctx, 4, drive.Operation{Kind: "chmod", Path: path, Mode: 0600}); err != nil {
		t.Fatal(err)
	}
	e, err = c.StatAtRevision(ctx, path, 5)
	if err != nil {
		t.Fatal(err)
	}
	failBarrier.Store(true)
	op.Data = bytes.Repeat([]byte("w"), len(data))
	s := c.CacheStats()
	if _, err = c.ApplyWriteWithPost(ctx, 5, e, op, true); !errors.Is(err, ErrPending) {
		t.Fatal("expected pending", err)
	}
	if now := c.CacheStats(); now.Entries != s.Entries || now.CleanBytes != s.CleanBytes {
		t.Fatal("failed barrier admitted data", now)
	}
	if state, err := c.VerifiedState(); err != nil || state != "pending" {
		t.Fatal(state, err)
	}
}
