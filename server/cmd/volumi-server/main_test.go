package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newFixture(t *testing.T) (string, config) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "test-server")
	if err := initialize(root, 1<<20); err != nil {
		t.Fatal(err)
	}
	c, err := readConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	return root, c
}

func TestSafeInit(t *testing.T) {
	root, c := newFixture(t)
	if err := initialize(root, 0); err != nil {
		t.Fatal(err)
	}
	got, err := readConfig(root)
	if err != nil || got.Workspace != c.Workspace || got.Quota != c.Quota {
		t.Fatal("identity changed")
	}
	if err := initialize(root, 2<<20); err == nil {
		t.Fatal("quota changed on repeat init")
	}
	if err := initialize(filepath.Dir(root), 0); err == nil {
		t.Fatal("accepted unrelated directory")
	}
	if err := os.Symlink(root, root+"-link"); err != nil {
		t.Fatal(err)
	}
	if err := initialize(root+"-link", 0); err == nil {
		t.Fatal("accepted symlink")
	}
	if err := os.Chmod(filepath.Join(root, "server.json"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfig(root); !errors.Is(err, errUnsafe) {
		t.Fatal("accepted loose permissions")
	}
}

func TestPairExchangeOnce(t *testing.T) {
	root, _ := newFixture(t)
	code, err := createCode(root)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for range cap(results) {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := exchange(root, code); results <- err }()
	}
	wg.Wait()
	close(results)
	count := 0
	for err := range results {
		if err == nil {
			count++
		} else if !errors.Is(err, errDenied) {
			t.Fatal(err)
		}
	}
	if count != 1 {
		t.Fatalf("exchanged code %d times", count)
	}
	code, err = createCode(root)
	if err != nil {
		t.Fatal(err)
	}
	if err = updateAuth(root, func(c *config) error { c.Expires = time.Now().Unix() - 1; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := exchange(root, code); !errors.Is(err, errDenied) {
		t.Fatal("expired code accepted")
	}
}

func TestAuthRevocationAndThrottle(t *testing.T) {
	root, c := newFixture(t)
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	g := &gateway{root: root, workspace: c.Workspace, handler: handler}
	perform := func(path, body, workspace, token string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Volumi-Workspace", workspace)
		rw := httptest.NewRecorder()
		g.ServeHTTP(rw, req)
		if rw.Code != want {
			t.Fatalf("status %d, want %d", rw.Code, want)
		}
		return rw
	}
	code, err := createCode(root)
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"code":%q}`, code)
	result := perform("/v1/pair", body, "", "", 200)
	var paired map[string]string
	if err := json.Unmarshal(result.Body.Bytes(), &paired); err != nil {
		t.Fatal(err)
	}
	if paired["workspace"] != c.Workspace || !validHex(paired["token"], 64) {
		t.Fatal("bad pairing response")
	}
	raw, err := os.ReadFile(filepath.Join(root, "server.json"))
	if err != nil || strings.Contains(string(raw), paired["token"]) || strings.Contains(string(raw), code) {
		t.Fatal("plaintext auth data persisted")
	}
	perform("/v1/status", "", "", paired["token"], 401)
	perform("/v1/status", "", c.Workspace, "", 401)
	perform("/v1/status", "", c.Workspace, paired["token"], 204)
	if err := revoke(root, paired["device"]); err != nil {
		t.Fatal(err)
	}
	perform("/v1/status", "", c.Workspace, paired["token"], 401)
	for range 11 {
		perform("/v1/pair", body, "", "", 401)
	}
	perform("/v1/pair", body, "", "", 429)
}

func TestListenerScope(t *testing.T) {
	for _, a := range []string{"0.0.0.0:0", "[::]:9443", "1.1.1.1:80", ":80", "example.com:80", "[::ffff:8.8.8.8]:42"} {
		if allowed(a, true) || allowed(a, false) {
			t.Fatal(a)
		}
	}
	for _, a := range []string{"192.168.1.10:8443", "100.64.0.1:9443"} {
		if allowed(a, false) || !allowed(a, true) {
			t.Fatal(a)
		}
	}
	if !allowed("127.0.0.1:0", false) {
		t.Fatal("loopback unavailable")
	}
}

func TestOfflineStableDoctor(t *testing.T) {
	root, _ := newFixture(t)
	if err := run([]string{"doctor", "--data-dir", root, "--verify-stable", "1"}); err == nil {
		t.Fatal("stale revision")
	}
	if err := run([]string{"doctor", "--data-dir", root, "--verify-stable", "0"}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"status", "--data-dir", root, "--verify-stable", "0"}); err == nil {
		t.Fatal("non-doctor")
	}
}

func TestReceiptPagesFreshInitOnly(t *testing.T) {
	root := filepath.Join(t.TempDir(), "fresh")
	args := []string{"init", "--data-dir", root, "--test-receipt-pages"}
	if err := run(args); err != nil {
		t.Fatal(err)
	}
	orig, err := readConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := run(args); !errors.Is(err, os.ErrExist) {
		t.Fatalf("reinit: %v", err)
	}
	if err := run([]string{"doctor", "--data-dir", root, "--test-receipt-pages"}); err == nil {
		t.Fatal("doctor accepted initialization flag")
	}
	if err := run([]string{"doctor", "--data-dir", root, "--verify-stable", "0"}); err != nil {
		t.Fatal(err)
	}
	if after, err := readConfig(root); err != nil || after.Workspace != orig.Workspace {
		t.Fatal("identity changed")
	}
	legacy, _ := newFixture(t)
	if err := run([]string{"init", "--data-dir", legacy, "--test-receipt-pages"}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("accepted legacy conversion: %v", err)
	}
}

func TestSnapshotCoalescesAndRetries(t *testing.T) {
	root := t.TempDir()
	live := runtimeInfo{PID: 123, Workspace: "fixture"}
	next := live.Status
	next.Revision = 17
	if err := refreshSnapshot(filepath.Join(root, "missing"), &live, next); err == nil || live.Revision != 0 {
		t.Fatal("failed publication advanced snapshot")
	}
	if err := refreshSnapshot(root, &live, next); err != nil {
		t.Fatal(err)
	}
	var observed runtimeInfo
	if err := readJSON(root, "running.json", &observed); err != nil || observed != live || observed.Revision != 17 || observed.PID != 123 {
		t.Fatal(observed, err)
	}
	if err := refreshSnapshot(filepath.Join(root, "missing"), &live, next); err != nil {
		t.Fatal("unchanged status touched disk")
	}
}
