package bridge

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"volumi.local/server/drive"
)

// Block the POST until request.tmp has been synced. The only visible record
// must still be the exact pending request throughout this interval.
func TestIdlePreparation(t *testing.T) {
	for _, scenario := range []string{"success", "conflict", "damaged", "replaced", "ambiguous"} {
		t.Run(scenario, func(t *testing.T) {
			root := privatePath(t)
			backend, err := drive.Open(filepath.Join(t.TempDir(), "store"), 8<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			entered := make(chan struct{})
			release := make(chan struct{})
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
						return
					}
				}
				if scenario == "ambiguous" {
					w.WriteHeader(503)
					return
				}
				backend.ServeHTTP(w, r)
			}))
			defer api.Close()
			c, err := New(api.URL, "fixture", "test")
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			defer cancel()
			if err = c.Open(ctx, root, false); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				rev := uint64(0)
				if scenario == "conflict" {
					rev = 3
				}
				done <- c.Apply(ctx, rev, drive.Operation{Kind: "create", Path: "/probe", Data: []byte("payload")})
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			for c.CacheStats().JournalFileSyncs < 3 {
				select {
				case <-ctx.Done():
					t.Fatal("idle sync did not overlap POST")
				case <-time.After(time.Millisecond):
				}
			}
			pending, err := readRecord(root, "fixture")
			if err != nil || pending.State != "pending" || pending.RequireSync {
				t.Fatal(err, pending.State)
			}
			staged := filepath.Join(root, "request.tmp")
			idle, err := encodeRecord(record{State: "idle", Workspace: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(staged)
			if err != nil || !bytes.Equal(raw, idle) {
				t.Fatal("staged bytes", err)
			}
			switch scenario {
			case "damaged":
				raw[0] ^= 1
				if err = os.WriteFile(staged, raw, 0600); err != nil {
					t.Fatal(err)
				}
			case "replaced":
				if err = os.Rename(staged, filepath.Join(root, "displaced")); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(staged, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			err = <-done
			state, readErr := readRecord(root, "fixture")
			stats := c.CacheStats()
			if readErr != nil || stats.JournalStages != 1 || stats.JournalPending != 1 || stats.JournalReceipt != 0 {
				t.Fatal(readErr, stats)
			}
			switch scenario {
			case "success":
				if err != nil || state.State != "idle" || stats.JournalReused != 1 || stats.JournalIdle != 2 || stats.JournalFileSyncs != 3 || stats.JournalDirSyncs != 3 {
					t.Fatal(err, state.State, stats)
				}
			case "conflict":
				if !errors.Is(err, ErrConflict) || state.State != "conflict" || !bytes.Equal(state.Body, pending.Body) || stats.JournalConflict != 1 || stats.JournalReused != 0 || stats.JournalFileSyncs != 4 {
					t.Fatal(err, state.State, stats)
				}
			default:
				want := ErrJournal
				if scenario == "ambiguous" {
					want = ErrPending
				}
				if !errors.Is(err, want) || state.State != "pending" || !bytes.Equal(state.Body, pending.Body) || stats.JournalReused != 0 || stats.JournalIdle != 1 {
					t.Fatal(err, state.State, stats)
				}
				if scenario != "ambiguous" {
					if _, err = c.VerifiedState(); !errors.Is(err, ErrJournal) {
						t.Fatal("not frozen", err)
					}
					if err = c.Close(); err != nil {
						t.Fatal(err)
					}
					if err = c.Open(ctx, root, false); err != nil {
						t.Fatal(err)
					}
					if got, err := c.VerifiedState(); err != nil || got != "idle" || backend.Status().Revision != 1 {
						t.Fatal(got, err)
					}
				}
			}
		})
	}
}
