package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A clock that steps back within a second must not make server.json invalid.
func TestShortClockStep(t *testing.T) {
	root, _ := newFixture(t)
	at := time.UnixMilli(1700000100800)
	try := func(code string, now time.Time) {
		_ = updateAuth(root, func(c *config) error { return verifyShort(root, c, code, now) })
		if _, err := readConfig(root); err != nil {
			t.Fatal("workspace locked out: ", err)
		}
	}
	code, err := issueShort(root, func() time.Time { return at })
	if err != nil {
		t.Fatal(err)
	}
	try(code, at)
	if code, err = issueShort(root, func() time.Time { return at.Add(100 * time.Millisecond) }); err != nil {
		t.Fatal(err)
	}
	try(code, at.Add(-100*time.Millisecond))
	if c, err := readConfig(root); err != nil || len(c.ShortAttempts) != 1 {
		t.Fatal(c.ShortAttempts, err)
	}
}

// A change reads the identity again once it owns the store.
func TestServiceIdentityRereadUnderLock(t *testing.T) {
	root, _ := newFixture(t)
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	f := serviceFiles{guidedParent(t), "/opt/volumi/bin/volumi-server"}
	if err = f.install(serviceSpec{real, "", identityAddress, identityPeer, "Desk"}); err != nil {
		t.Fatal(err)
	}
	stale, _ := f.load()
	next, err := f.renew()
	if err != nil {
		t.Fatal(err)
	}
	owner, err := lock(real, "owner.lock", syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	r, release, err := f.reload(stale.Spec, owner)
	if err != nil || !bytes.Equal(r.Certificate, next.Certificate) {
		t.Fatal("stale identity", err)
	}
	release()
}

// Stopping ends a long poll at once.
func TestWatchEndsOnStop(t *testing.T) {
	stop := make(chan struct{})
	close(stop)
	g := &gateway{stopping: stop, watchRevision: func(uint64) <-chan struct{} { return make(chan struct{}) }}
	begin, w := time.Now(), httptest.NewRecorder()
	if g.waitForRevision(w, httptest.NewRequest(http.MethodGet, "/v1/watch?revision=1", nil)) || w.Code != 503 || time.Since(begin) > time.Second {
		t.Fatal(w.Code, time.Since(begin))
	}
}
