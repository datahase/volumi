package nfs3

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

func TestExclusiveGroupRPC(t *testing.T) {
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
	store, err := drive.CreateJournal(filepath.Join(dir, "store"), 64<<20)
	must(err)
	defer store.Close()
	var key string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("X-Volumi-Hold")
		if r.URL.Path == "/v1/hold" && len(h) == 64 && key == "" {
			key = h
			fmt.Fprint(w, `{"held":true,"revision":0}`)
			return
		}
		if h == "" || key != h {
			w.WriteHeader(409)
			return
		}
		store.ServeHTTP(w, r)
	}))
	defer api.Close()
	c, err := bridge.New(api.URL, "fixture", "device")
	must(err)
	defer c.Close()
	journal := filepath.Join(dir, "journal")
	must(c.OpenDurable(ctx, journal))
	_, err = c.AcquireDurableHold(ctx, journal)
	must(err)
	must(c.EnableMetadataWindow())
	b, root, err := NewDriveBackend(ctx, c)
	must(err)
	svc := Service{Backend: b, Stable: true, Verifier: [8]byte{1}}
	s, err := NewRPC(rpcExport, 501, root, svc.Call)
	must(err)
	s.mounted = true
	s.EnableWriteBatching()
	s.EnableContiguousWrites(b)
	s.EnableCreateGroups(b)
	create := func(xid, uid uint32, name string) []byte {
		var args writer3
		args.opaque(root)
		args.opaque([]byte(name))
		args.word(2)
		args.hyper(uint64(xid))
		return rpcCall(xid, rpcNFS, 8, uid, args)
	}
	a, d := create(1, 501, "a"), create(2, 501, "b")
	attempt := func(next []byte) [][]byte {
		buf := bufio.NewReader(bytes.NewReader(framed(next)))
		_, err := buf.Peek(1)
		must(err)
		results := s.tryBatch(ctx, a, buf)
		if len(results) == 0 && buf.Buffered() != len(next)+4 {
			t.Fatal("consumed fallback")
		}
		return results
	}
	for _, other := range [][]byte{a, create(2, 501, "a"), create(2, 500, "b"), create(2, 501, ".."), d[:len(d)-4], batchCall(2, 0, "data")} {
		if attempt(other) != nil || store.Status().Revision != 0 {
			t.Fatal("crossed boundary")
		}
	}
	before := c.CacheStats().Requests
	replies := attempt(d)
	if len(replies) != 2 || store.Status().Revision != 1 || c.CacheStats().Requests != before+1 {
		t.Fatal("group", len(replies), store.Status().Revision, replies)
	}
	for i, call := range [][]byte{a, d} {
		reply := replies[i]
		if len(reply) != 80 || binary.BigEndian.Uint32(reply[24:]) != 0 || !bytes.Equal(s.answer(ctx, call), reply) {
			t.Fatal("reply or replay", reply)
		}
		e, err := c.Stat(ctx, []string{"/a", "/b"}[i])
		must(err)
		if e.Mode != 0600 || e.Size != 0 || e.Version != 1 || binary.BigEndian.Uint64(e.CreateVerifier) != uint64(i+1) || b.initial[e.Inode] != 1 || b.handles[string(reply[36:68])] != e.Inode {
			t.Fatal(e)
		}
	}
	if attempt(d) != nil || store.Status().Revision != 1 {
		t.Fatal("duplicate submission")
	}
	if groups, n := s.CreateStats(); groups != 1 || n != 2 {
		t.Fatal(groups, n)
	}
	must(c.Stable(ctx, 1))
}
