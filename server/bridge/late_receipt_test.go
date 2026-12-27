package bridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"volumi.local/server/drive"
)

// A client that lost a reply returns after another writer has made enough
// changes to compact its receipt, and after the server has restarted. It must
// learn that its change committed, and never apply it again.
func TestLateReceiptAfterCompaction(t *testing.T) {
	for _, committed := range []bool{true, false} {
		t.Run(fmt.Sprintf("committed=%t", committed), func(t *testing.T) {
			ctx := context.Background()
			dir := filepath.Join(t.TempDir(), "store")
			store, err := drive.CreateIndexed(dir, 64<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { store.Close() }()
			var lost atomic.Bool
			lost.Store(true)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if lost.Load() {
					if r.Method == "POST" && committed {
						store.ServeHTTP(httptest.NewRecorder(), r)
					}
					w.WriteHeader(503)
					return
				}
				store.ServeHTTP(w, r)
			}))
			defer api.Close()
			connect := func(journal string) (*Client, error) {
				c, err := New(api.URL, "workspace", "synthetic")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close() })
				return c, c.Open(ctx, journal, true)
			}
			journal := privatePath(t)
			c, err := connect(journal)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/mine"}); !errors.Is(err, ErrPending) {
				t.Fatal(err)
			}
			c.Close()
			lost.Store(false)
			other, err := connect(privatePath(t))
			if err != nil {
				t.Fatal(err)
			}
			first := store.Status().Revision
			for i := range uint64(600) {
				kind := "mkdir"
				if i%2 == 1 {
					kind = "rmdir"
				}
				if err := other.Apply(ctx, first+i, drive.Operation{Kind: kind, Path: "/other"}); err != nil {
					t.Fatal(i, err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if store, err = drive.OpenExisting(dir, 64<<20); err != nil {
				t.Fatal(err)
			}
			c, err = connect(journal)
			if committed && err != nil || !committed && !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
			if store.Status().Revision != first+600 {
				t.Fatal("applied again", store.Status())
			}
			if committed {
				if err := c.Apply(ctx, first+600, drive.Operation{Kind: "unlink", Path: "/mine"}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
