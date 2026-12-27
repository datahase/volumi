package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"volumi.local/server/drive"
)

// A loopback hold gateway double around the real store. Server-side
// persistence and revocation have separate cmd/volumi-server tests.
type holdPeer struct {
	mu                           sync.Mutex
	key, fault                   string
	acquires, releases, barriers int
	store                        *drive.Store
}

func (g *holdPeer) set(fault string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fault = fault
}

func (g *holdPeer) counts() (int, int, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.acquires, g.releases, g.barriers
}

func (g *holdPeer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+holdFixtureToken || r.Header.Get("X-Volumi-Workspace") != "synthetic" || g.fault == "revoked" {
		w.WriteHeader(401)
		return
	}
	key := r.Header.Get("X-Volumi-Hold")
	switch r.URL.Path {
	case "/v1/hold":
		g.acquires++
		if len(key) != 64 || r.Method != "POST" || (g.key != "" && g.key != key) {
			w.WriteHeader(409)
			return
		}
		g.key = key
		if g.fault == "lose-claim" {
			w.WriteHeader(503)
			return
		}
		if g.fault == "malformed" {
			fmt.Fprint(w, `{"held":false,"held":true,"revision":0}`)
			return
		}
		fmt.Fprintf(w, `{"held":true,"revision":%d}`, g.store.Status().Revision)
		return
	case "/v1/release":
		g.releases++
		if key == "" || key != g.key || r.Method != "POST" {
			w.WriteHeader(409)
			return
		}
		if g.fault == "before-release" {
			w.WriteHeader(503)
			return
		}
		g.key = ""
		if g.fault == "lose-release" {
			w.WriteHeader(503)
			return
		}
		fmt.Fprint(w, `{"released":true}`)
		return
	}
	if g.fault != "ignored" && ((key != "" && key != g.key) || (g.key != "" && key == "" && r.Method != "GET")) {
		w.WriteHeader(409)
		return
	}
	if r.URL.Path == "/v1/stable" {
		g.barriers++
		if g.fault == "barrier" {
			w.WriteHeader(503)
			return
		}
	}
	if g.fault == "pending" && strings.HasPrefix(r.URL.Path, "/v1/mutations") {
		w.WriteHeader(503)
		return
	}
	g.store.ServeHTTP(w, r)
}

const holdFixtureToken = "synthetic-device-credential"

func holdFixture(t *testing.T) (context.Context, *holdPeer, string, string) {
	t.Helper()
	dir := privatePath(t)
	s, err := drive.Open(filepath.Join(t.TempDir(), "store"), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g := &holdPeer{store: s}
	api := httptest.NewServer(g)
	t.Cleanup(api.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	return ctx, g, api.URL, dir
}

func openHolder(t *testing.T, ctx context.Context, url, dir string) *Client {
	t.Helper()
	c, err := New(url, "synthetic", holdFixtureToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err = c.OpenDurable(ctx, dir); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDurableHoldRestart(t *testing.T) {
	ctx, g, url, dir := holdFixture(t)
	c := openHolder(t, ctx, url, dir)
	g.set("lose-claim")
	if _, err := c.AcquireDurableHold(ctx, dir); err == nil || c.Held() {
		t.Fatal("ambiguous hold")
	}
	key := c.hold
	raw, err := os.ReadFile(filepath.Join(dir, holdFile))
	if err != nil || len(raw) != 65 || raw[0] != holdClaim || bytes.Contains(raw, []byte(holdFixtureToken)) || bytes.Contains(raw, []byte(key)) {
		t.Fatal("ticket")
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	g.set("")
	c = openHolder(t, ctx, url, dir)
	if rev, err := c.AcquireDurableHold(ctx, dir); err != nil || rev != 0 || !c.Held() || c.hold != key {
		t.Fatal("resume claim", rev, err)
	}
	other, err := New(url, "synthetic", holdFixtureToken)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err = other.Open(ctx, dir, false); err == nil {
		t.Fatal("same journal admitted twice")
	}
	otherDir := privatePath(t)
	competing := openHolder(t, ctx, url, otherDir)
	if _, err = competing.AcquireDurableHold(ctx, otherDir); err == nil || competing.Held() {
		t.Fatal("stole hold")
	}
	g.set("pending")
	if err = c.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/one", Data: []byte("payload")}); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	if err = c.ReleaseDurableHold(ctx, dir); !errors.Is(err, ErrPending) {
		t.Fatal("release with pending", err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	g.set("")
	if err = other.Open(ctx, dir, true); !errors.Is(err, ErrJournal) || other.journal != nil {
		t.Fatal("ordinary mode replayed before resuming hold", err)
	}
	c = openHolder(t, ctx, url, dir)
	if rev, err := c.AcquireDurableHold(ctx, dir); err != nil || rev != 0 || !c.Held() || c.hold != key {
		t.Fatal("resume active", rev, err)
	}
	if err = c.Reconcile(ctx, true); err != nil {
		t.Fatal(err)
	}
	e, err := c.StatAtRevision(ctx, "/one", 1)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := c.Read(ctx, e, 0, 7); err != nil || string(data) != "payload" {
		t.Fatal(err)
	}
	if err = c.ReleaseDurableHold(ctx, dir); err != nil || c.Held() {
		t.Fatal(err)
	}
	if a, r, b := g.counts(); a != 3 || r != 1 || b != 1 {
		t.Fatal(a, r, b)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	c = openHolder(t, ctx, url, dir)
	if rev, err := c.AcquireDurableHold(ctx, dir); err != nil || rev != 1 || c.hold == key {
		t.Fatal("spent key", rev, err)
	}
	if err = c.ReleaseDurableHold(ctx, dir); err != nil {
		t.Fatal(err)
	}
}

func TestDurableHoldFences(t *testing.T) {
	for _, fault := range []string{"ignored", "malformed", "tampered", "revoked", "leaf", "token", "symlink", "directory", "lost-fence", "barrier", "lose-release", "before-release"} {
		t.Run(fault, func(t *testing.T) {
			ctx, g, url, dir := holdFixture(t)
			c := openHolder(t, ctx, url, dir)
			if fault == "ignored" || fault == "malformed" {
				g.set(fault)
				if _, err := c.AcquireDurableHold(ctx, dir); err == nil || c.Held() {
					t.Fatal("unsupported response")
				}
				return
			}
			if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
				t.Fatal(err)
			}
			if fault == "barrier" || fault == "lose-release" || fault == "before-release" {
				g.set(fault)
				if err := c.ReleaseDurableHold(ctx, dir); err == nil {
					t.Fatal("false release")
				}
				if fault == "barrier" {
					if _, r, _ := g.counts(); r != 0 {
						t.Fatal("release crossed failed sync")
					}
					return
				}
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			c = openHolder(t, ctx, url, dir)
			g.set("")
			name := filepath.Join(dir, holdFile)
			switch fault {
			case "tampered":
				raw, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				raw[0] = holdReleased
				if err = os.WriteFile(name, raw, 0600); err != nil {
					t.Fatal(err)
				}
			case "revoked":
				g.set(fault)
			case "leaf":
				c.journalEndpoint += "#leaf-sha256=changed"
			case "token":
				c.token = "other"
			case "symlink":
				if err := os.Rename(name, name+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(name+".old", name); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Rename(dir, dir+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			case "lost-fence":
				g.mu.Lock()
				g.key = ""
				g.mu.Unlock()
			}
			if _, err := c.AcquireDurableHold(ctx, dir); err == nil || c.Held() {
				t.Fatal("invalid recovery")
			}
			if fault == "before-release" || fault == "lose-release" {
				err := c.ReleaseDurableHold(ctx, dir)
				if (err == nil) != (fault == "before-release") {
					t.Fatal("unproven release", err)
				}
			}
			if a, _, _ := g.counts(); a != 1 {
				t.Fatal("unexpected reacquisition", a)
			}
		})
	}
}

// Exit without Close or a release request to exercise actual lock cleanup.
func TestDurableHoldProcessExit(t *testing.T) {
	if os.Getenv("VOLUMI_TEST_HOLD_EXIT") == "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		dir := os.Getenv("VOLUMI_TEST_HOLD_DIR")
		c := openHolder(t, ctx, os.Getenv("VOLUMI_TEST_HOLD_URL"), dir)
		if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
			t.Fatal(err)
		}
		os.Exit(27)
	}
	ctx, g, url, dir := holdFixture(t)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDurableHoldProcessExit$")
	cmd.Env = append(os.Environ(), "VOLUMI_TEST_HOLD_EXIT=1", "VOLUMI_TEST_HOLD_DIR="+dir, "VOLUMI_TEST_HOLD_URL="+url)
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 27 {
		t.Fatal(err)
	}
	c := openHolder(t, ctx, url, dir)
	if _, err = c.AcquireDurableHold(ctx, dir); err != nil || !c.Held() {
		t.Fatal(err)
	}
	if a, _, _ := g.counts(); a != 1 {
		t.Fatal(a)
	}
	if err = c.ReleaseDurableHold(ctx, dir); err != nil {
		t.Fatal(err)
	}
}

func TestDurableHoldQueueBinding(t *testing.T) {
	ctx, g, url, dir := holdFixture(t)
	c := openHolder(t, ctx, url, dir)
	if c.RequireActiveTicket(dir) == nil {
		t.Fatal("missing ticket accepted")
	}
	if _, err := c.AcquireHold(ctx); err == nil {
		t.Fatal("ordinary mode acquired durable journal")
	}
	if err := c.Reconcile(ctx, true); !errors.Is(err, ErrJournal) {
		t.Fatal("reconciliation before hold", err)
	}
	if err := c.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/forbidden"}); !errors.Is(err, ErrJournal) {
		t.Fatal("published before hold", err)
	}
	if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := c.ReleaseHold(ctx); err == nil {
		t.Fatal("ordinary release bypassed durable hold")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Open(ctx, privatePath(t), false); !errors.Is(err, ErrJournal) {
		t.Fatal("stale owner escaped its journal", err)
	}
	c = openHolder(t, ctx, url, dir)
	if err := c.RequireActiveTicket(dir); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, holdFile)
	if err := os.Rename(name, name+".old"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AcquireDurableHold(ctx, dir); !errors.Is(err, ErrJournal) {
		t.Fatal("missing FIFO ticket replaced", err)
	}
	if a, r, _ := g.counts(); a != 1 || r != 0 {
		t.Fatal(a, r)
	}
}
