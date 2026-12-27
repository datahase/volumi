package drive

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A mutation verifies the blocks it added, not every large file in the store.
// The explicit check, and the first mutation after an open, still read all.
func TestStableMutationChecksNewBlocks(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	s, err := CreateJournal(root, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	send := func(id string, rev uint64, seed int64) int {
		data := make([]byte, 200<<10) // more than one log record holds inline
		rand.New(rand.NewSource(seed)).Read(data)
		r := httptest.NewRequest(http.MethodPost, "/v1/stable-mutations", bytes.NewReader(mutation(id, rev, Operation{Kind: "create", Path: "/" + id, Data: data})))
		r.Header.Set("X-Volumi-Hold", "k")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	damage := func(name string) {
		t.Helper()
		parts := s.state.Live.parts(stat(t, s, name))
		file := slices.IndexFunc(parts, func(key string) bool { return s.proven[key] })
		if file < 0 {
			t.Fatal("no block outside the log")
		}
		f, err := os.OpenFile(filepath.Join(root, parts[file]), os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.Write([]byte("damage"))
		f.Close()
	}
	if send("a", 0, 1) != 200 || send("b", 1, 2) != 200 {
		t.Fatal("setup")
	}
	if len(s.proven) < 2 {
		t.Fatal(len(s.proven))
	}
	damage("/a")
	if send("c", 2, 3) != 200 {
		t.Fatal("an old block was read again")
	}
	if err := s.syncScopeLocked(context.Background(), 0); !errors.Is(err, corrupt) {
		t.Fatal("the full check missed the damage", err)
	}
	s.Close()
	again, err := OpenExisting(root, 8<<20)
	if err != nil {
		return // refused at open, which is stricter
	}
	s = again
	if send("d", 3, 4) == 200 {
		t.Fatal("the first barrier after an open trusted an unread block")
	}
}
