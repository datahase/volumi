package bridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"volumi.local/server/drive"
)

func TestHeldCommitPublication(t *testing.T) {
	for _, scenario := range []string{"restart", "wrong-inode", "lost", "damaged", "replacement", "directory"} {
		t.Run(scenario, func(t *testing.T) {
			root := privatePath(t)
			backend, err := drive.Open(filepath.Join(t.TempDir(), "store"), 8<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			var barriers atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/hold":
					fmt.Fprint(w, `{"held":true,"revision":0}`)
				case "/v1/stable":
					barriers.Add(1)
					if r.URL.Query().Get("inode") == "" {
						fmt.Fprint(w, `{"stable":true,"revision":1}`)
						return
					}
					path := filepath.Join(root, "request")
					switch scenario {
					case "wrong-inode":
						fmt.Fprint(w, `{"fileStable":true,"revision":1,"inode":4}`)
						return
					case "lost":
						w.WriteHeader(503)
						return
					case "damaged":
						if err := os.WriteFile(path, []byte("invalid"), 0600); err != nil {
							t.Error(err)
						}
					case "replacement":
						raw, err := os.ReadFile(path)
						if err != nil {
							t.Error(err)
							return
						}
						if err = os.Rename(path, path+".old"); err != nil {
							t.Error(err)
							return
						}
						if err = os.WriteFile(path, raw, 0600); err != nil {
							t.Error(err)
						}
					case "directory":
						if err := os.Rename(root, root+".old"); err != nil {
							t.Error(err)
							return
						}
						if err := os.Mkdir(root, 0700); err != nil {
							t.Error(err)
							return
						}
						if err := os.Rename(filepath.Join(root+".old", "request"), path); err != nil {
							t.Error(err)
						}
					}
					fmt.Fprint(w, `{"fileStable":true,"revision":1,"inode":3}`)
				default:
					backend.ServeHTTP(w, r)
				}
			}))
			defer api.Close()
			c, err := New(api.URL, "fixture", "test")
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			ctx := context.Background()
			if err = c.Open(ctx, root, false); err != nil {
				t.Fatal(err)
			}
			if _, err = c.AcquireHold(ctx); err != nil {
				t.Fatal(err)
			}
			if err = c.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/probe", Data: []byte("payload")}); err != nil {
				t.Fatal(err)
			}
			if err = c.PrepareCommit(ctx); err != nil {
				t.Fatal(err)
			}
			err = c.CommitFile(ctx, 1, 3)
			stats := c.CacheStats()
			if barriers.Load() != 1 || stats.JournalFileSyncs != 3 || stats.JournalDirSyncs != 3 {
				t.Fatal(err, stats)
			}
			switch scenario {
			case "restart":
				if err != nil || stats.JournalChecks != 3 || stats.JournalDirReused != 2 {
					t.Fatal(err, stats)
				}
				if err = c.Stable(ctx, 1); err != nil || c.CacheStats().JournalDirSyncs != 5 {
					t.Fatal(err, c.CacheStats())
				}
				if err = c.Close(); err != nil {
					t.Fatal(err)
				}
				if err = c.Open(ctx, root, false); err != nil {
					t.Fatal(err)
				}
				if err = c.CommitFile(ctx, 1, 3); err != nil || c.CacheStats().JournalDirSyncs != 7 || barriers.Load() != 3 {
					t.Fatal(err, c.CacheStats())
				}
			case "wrong-inode", "lost":
				if err == nil || stats.JournalDirReused != 1 {
					t.Fatal(err, stats)
				}
			default:
				if !errors.Is(err, ErrJournal) || stats.JournalDirReused != 1 || !errors.Is(c.CommitFile(ctx, 1, 3), ErrJournal) || barriers.Load() != 1 {
					t.Fatal(err, stats)
				}
			}
		})
	}
}
