package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func treeHash(t *testing.T, root string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		fmt.Fprintf(h, "%s %x\n", path, sha256.Sum256(body))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func TestRemoveKeepsFilesAndRestores(t *testing.T) {
	root, c := newFixture(t)
	neighbour, _ := newFixture(t)
	g, store := openFixtureGateway(t, root, c)
	token, other := pairFixture(t, root)["token"], pairFixture(t, neighbour)["token"]
	key := strings.Repeat("a", 64)
	call := func(token, secret, method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		rw := holdRequest(g, token, secret, method, path, body)
		if rw.Code != status {
			t.Fatalf("%s %s %s got %d %s, want %d", method, path, body, rw.Code, rw.Body, status)
		}
		return rw
	}
	ask := func(workspace string, revision int) string {
		return fmt.Sprintf(`{"workspace":%q,"revision":%d}`, workspace, revision)
	}
	call(token, "", "POST", "/v1/mutations", firstCreate, 200)
	files, beside := treeHash(t, filepath.Join(root, "store")), treeHash(t, neighbour)

	// Looking changes nothing.
	before := treeHash(t, root)
	var seen removal
	if json.Unmarshal(call(token, "", "GET", "/v1/remove", "", 200).Body.Bytes(), &seen) != nil ||
		seen != (removal{Workspace: c.Workspace, Revision: 1}) {
		t.Fatalf("%+v", seen)
	}
	// Another drive's Mac, another drive, an old view, a path and junk are refused.
	call(other, "", "GET", "/v1/remove", "", 401)
	call(other, "", "POST", "/v1/remove", ask(c.Workspace, 1), 401)
	for body, status := range map[string]int{
		ask(strings.Repeat("0", 32), 1): 409, ask(c.Workspace, 0): 409, ask(c.Workspace, 2): 409,
		ask("../../../../etc", 1): 400, ask(root, 1): 400, "": 400, "{}": 400,
		`{"workspace":"` + c.Workspace + `","revision":1,"path":"/"}`: 400, ask(c.Workspace, 1) + "{}": 400,
	} {
		call(token, "", "POST", "/v1/remove", body, status)
	}
	call(token, "", "DELETE", "/v1/remove", "", 405)
	call(token, "", "POST", "/v1/remove?force=1", ask(c.Workspace, 1), 400)
	if treeHash(t, root) != before {
		t.Fatal("a refused request changed the drive")
	}
	// A Mac that has it mounted keeps it, also against its own second request.
	call(token, key, "POST", "/v1/hold", "", 200)
	if body := call(token, "", "POST", "/v1/remove", ask(c.Workspace, 1), 409).Body.String(); !strings.Contains(body, "EHELD") {
		t.Fatal(body)
	}
	call(token, key, "POST", "/v1/remove", ask(c.Workspace, 1), 400)
	call(token, key, "POST", "/v1/release", "", 200)

	// A failed publication leaves the drive in service.
	if err := os.Chmod(root, 0500); err != nil {
		t.Fatal(err)
	}
	call(token, "", "POST", "/v1/remove", ask(c.Workspace, 1), 503)
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	call(token, "", "GET", "/v1/status", "", 200)

	for range 2 { // The second one is the retry after a lost answer.
		if json.Unmarshal(call(token, "", "POST", "/v1/remove", ask(c.Workspace, 1), 200).Body.Bytes(), &seen) != nil || !seen.Removed {
			t.Fatalf("%+v", seen)
		}
	}
	// A retry must publish again. The first one may have missed its sync.
	if err := os.Chmod(root, 0500); err != nil {
		t.Fatal(err)
	}
	call(token, "", "POST", "/v1/remove", ask(c.Workspace, 1), 503)
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	call(token, "", "GET", "/v1/status", "", 410)
	call(token, "", "GET", "/v1/list?path=/", "", 410)
	call(token, key, "POST", "/v1/hold", "", 410)
	if body := call(token, "", "POST", "/v1/mutations", nextCreate, 410).Body.String(); !strings.Contains(body, "EREMOVED") {
		t.Fatal(body)
	}
	if _, err := createCode(root); !errors.Is(err, errRemoved) {
		t.Fatal(err)
	}
	if treeHash(t, filepath.Join(root, "store")) != files || treeHash(t, neighbour) != beside {
		t.Fatal("removal touched files")
	}
	for _, action := range []string{"serve", "status", "doctor"} {
		if err := run([]string{action, "--data-dir", root}); !errors.Is(err, errRemoved) || !strings.Contains(err.Error(), "restore") {
			t.Fatal(action, err)
		}
	}

	owner, err := lock(root, "owner.lock", 2|4)
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreDrive(root); err == nil || !strings.Contains(err.Error(), "Stop that server") {
		t.Fatal(err)
	}
	owner.Close()
	store.Close()
	if err := run([]string{"restore", "--data-dir", root}); err != nil {
		t.Fatal(err)
	}
	if err := restoreDrive(root); err == nil {
		t.Fatal("restored twice")
	}
	c, err = readConfig(root)
	if err != nil || len(c.Devices) != 0 {
		t.Fatal(c, err)
	}
	g, _ = openFixtureGateway(t, root, c)
	call(token, "", "GET", "/v1/status", "", 401)
	token = pairFixture(t, root)["token"]
	if body := call(token, "", "GET", "/v1/list?path=/", "", 200).Body.String(); !strings.Contains(body, "/first") {
		t.Fatal(body)
	}
	call(token, "", "POST", "/v1/mutations", nextCreate, 200)
}

func TestRemovedMarkFailsClosed(t *testing.T) {
	root, c := newFixture(t)
	for _, bad := range []config{{Format: 3}, {Format: 1, Removed: 5}, {Format: 3, Removed: -1}, {Format: 3, Removed: 5, HoldHash: strings.Repeat("a", 64)}} {
		bad.Workspace, bad.Quota, bad.Devices = c.Workspace, c.Quota, c.Devices
		if err := publish(root, "server.json", bad); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(root); !errors.Is(err, errUnsafe) {
			t.Fatal(bad, err)
		}
	}
}

// The unit has Restart=on-failure without a limit. An error here would loop.
func TestServiceOfRemovedDriveStopsCleanly(t *testing.T) {
	root, _ := newFixture(t)
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	f := serviceFiles{guidedParent(t), "/opt/volumi/bin/volumi"}
	spec := serviceSpec{root, "", identityAddress, identityPeer, "Desk"}
	if err := f.install(spec); err != nil {
		t.Fatal(err)
	}
	if err := updateAuth(root, func(c *config) error { c.Format, c.Removed = 3, 5; return nil }); err != nil {
		t.Fatal(err)
	}
	r, err := f.load()
	if err != nil {
		t.Fatal(err)
	}
	r.Certificate = nil // An expired one must not bring the loop back either.
	stderr := os.Stderr
	defer func() { os.Stderr = stderr }()
	out, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	os.Stderr = out
	err = f.run(r)
	os.Stderr = stderr
	text, readErr := os.ReadFile(out.Name())
	if err != nil || readErr != nil || !strings.Contains(string(text), "restore --data-dir "+guidedQuote(root)) {
		t.Fatal(err, readErr, string(text))
	}
	if err := f.install(spec); !errors.Is(err, errRemoved) || !strings.Contains(err.Error(), "restore") {
		t.Fatal(err)
	}
	if _, err := f.renew(); !errors.Is(err, errRemoved) || !strings.Contains(err.Error(), "restore") {
		t.Fatal(err)
	}
	// Any other failure stays one.
	if err := restoreDrive(root); err != nil {
		t.Fatal(err)
	}
	if f.run(r) == nil {
		t.Fatal("ran without a certificate")
	}
}
