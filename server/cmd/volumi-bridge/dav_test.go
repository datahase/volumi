package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

func TestBridgeAgainstDrive(t *testing.T) {
	storage, err := drive.Open(filepath.Join(t.TempDir(), "drive"), 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Volumi-Workspace") != "sample" || r.Header.Get("Authorization") != "Bearer test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		storage.ServeHTTP(w, r)
	}))
	defer api.Close()
	client, err := bridge.New(api.URL, "sample", "test")
	if err != nil {
		t.Fatal(err)
	}
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	if err := client.Open(context.Background(), filepath.Join(parent, "journal"), false); err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	h := newHandler("127.0.0.1:8765", "/private", "control", client)
	const base = "http://127.0.0.1:8765/private"
	call := func(method, name string, body io.Reader, headers map[string]string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, base+name, body)
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		response := httptest.NewRecorder()
		h.ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("%s %s => %d, want %d", method, name, response.Code, want)
		}
		return response
	}
	if got := call("OPTIONS", "/", nil, nil, 200).Header().Get("DAV"); got != "1, 2" {
		t.Fatal(got)
	}
	call("MKCOL", "/folder/", nil, nil, 201)
	call("PUT", "/folder/hello%20world", strings.NewReader("abc\x00xyz"), nil, 201)
	listing := call("PROPFIND", "/folder/", nil, map[string]string{"Depth": "1"}, 207)
	if !strings.Contains(listing.Body.String(), "hello%20world") {
		t.Fatalf("missing escaped resource: %s", listing.Body)
	}
	part := call("GET", "/folder/hello%20world", nil, map[string]string{"Range": "bytes=1-3"}, 206)
	if !bytes.Equal(part.Body.Bytes(), []byte{'b', 'c', 0}) {
		t.Fatalf("range %q", part.Body)
	}
	call("PUT", "/folder/hello%20world", strings.NewReader("oops"), map[string]string{"If-None-Match": "*"}, 412)
	call("PUT", "/folder/hello%20world", strings.NewReader("oops"), map[string]string{"If-Match": "\"old\""}, 412)
	call("PUT", "/target", strings.NewReader("old"), nil, 201)
	call("MOVE", "/missing", nil, map[string]string{"Destination": base + "/target", "Overwrite": "T"}, 403)
	if got := call("GET", "/target", nil, nil, 200).Body.String(); got != "old" {
		t.Fatal("failed MOVE altered destination")
	}
	call("MOVE", "/folder/hello%20world", nil, map[string]string{"Destination": base + "/target", "Overwrite": "T"}, 204)
	if got := call("GET", "/target", nil, nil, 200).Body.String(); got != "abc\x00xyz" {
		t.Fatalf("moved contents %q", got)
	}
	call("GET", "/folder/hello%20world", nil, nil, 404)
	call("PUT", "/target", io.MultiReader(strings.NewReader("partial"), failedReader{}), nil, 413)
	call("PUT", "/target", bytes.NewReader(make([]byte, bridge.MaxTransfer+1)), nil, 413)
	if got := call("GET", "/target", nil, nil, 200).Body.String(); got != "abc\x00xyz" {
		t.Fatal("failed PUT altered destination")
	}
	const lockBody = `<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`
	token := call("LOCK", "/target", strings.NewReader(lockBody), map[string]string{"Depth": "0"}, 200).Header().Get("Lock-Token")
	if token == "" {
		t.Fatal("LOCK did not issue a token")
	}
	call("PUT", "/target", strings.NewReader("locked"), nil, 423)
	call("PUT", "/target", strings.NewReader("updated"), map[string]string{"If": "(" + token + ")"}, 201)
	call("UNLOCK", "/target", nil, map[string]string{"Lock-Token": token}, 204)
	if got := call("GET", "/target", nil, nil, 200).Body.String(); got != "updated" {
		t.Fatalf("lost update: %q", got)
	}
	call("DELETE", "/target", nil, nil, 204)
	call("DELETE", "/folder/", nil, nil, 204)
	call("GET", "/target", nil, nil, 404)
	ctx := context.Background()
	revision, err := client.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Apply(ctx, revision, drive.Operation{Kind: "create", Path: "/protected", Mode: 0400, Data: []byte("original")}); err != nil {
		t.Fatal(err)
	}
	// x/net/webdav maps the rejected PUT's Stat error to Method Not Allowed.
	call("PUT", "/protected", strings.NewReader("forbidden"), nil, 405)
	if state, err := client.VerifiedState(); err != nil || state != "idle" {
		t.Fatalf("denial fenced the journal: %s %v", state, err)
	}
	if got := call("GET", "/protected", nil, nil, 200).Body.String(); got != "original" {
		t.Fatal("denied PUT modified file")
	}
	call("PUT", "/permitted", strings.NewReader("allowed"), nil, 201)
	if got := call("GET", "/permitted", nil, nil, 200).Body.String(); got != "allowed" {
		t.Fatal("permitted update lost")
	}
	if got, err := client.Revision(ctx); err != nil || got != revision+2 {
		t.Fatalf("unexpected revision %d, %v", got, err)
	}
}

type failedReader struct{}

func (failedReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestRestrictions(t *testing.T) {
	for _, server := range []string{"http://0.0.0.0:80", "https://example.test", "http://127.0.0.1:80@evil.test", "http://127.0.0.1:80/path"} {
		if _, err := bridge.New(server, "w", "t"); err == nil {
			t.Fatalf("accepted %s", server)
		}
	}
	h := newHandler("127.0.0.1:8765", "/private", "control", nil)
	for _, url := range []string{"http://other/private/data", "http://127.0.0.1:8765/other/", "http://127.0.0.1:8765/private/../escape", "http://127.0.0.1:8765/private/%2e%2e/file"} {
		r := httptest.NewRequest("GET", url, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != 404 {
			t.Fatalf("accepted %s", url)
		}
	}
}
