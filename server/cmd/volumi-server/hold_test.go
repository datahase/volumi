package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"volumi.local/server/drive"
)

func pairFixture(t *testing.T, root string) map[string]string {
	t.Helper()
	code, err := createCode(root)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := exchange(root, code)
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

func openFixtureGateway(t *testing.T, root string, c config) (*gateway, *drive.Store) {
	t.Helper()
	store, err := drive.OpenExisting(filepath.Join(root, "store"), c.Quota)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return &gateway{root: root, workspace: c.Workspace, handler: store, watchRevision: store.WatchRevision}, store
}

func holdRequest(g *gateway, token, secret, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Volumi-Workspace", g.workspace)
	if secret != "" {
		req.Header.Set(holdHeader, secret)
	}
	rw := httptest.NewRecorder()
	g.ServeHTTP(rw, req)
	return rw
}

const firstCreate = `{"id":"create","expectedRevision":0,"ops":[{"kind":"create","path":"/first","mode":384}]}`
const nextCreate = `{"id":"next","expectedRevision":1,"ops":[{"kind":"create","path":"/next","mode":384}]}`

func TestHoldAuthenticatedRestartAndReplay(t *testing.T) {
	root, c := newFixture(t)
	g, s := openFixtureGateway(t, root, c)
	auth := pairFixture(t, root)
	token := auth["token"]
	key, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	post := func(token, secret, path, body string, status int) []byte {
		t.Helper()
		rw := holdRequest(g, token, secret, "POST", path, body)
		if rw.Code != status {
			t.Fatalf("%s got %d, want %d", path, rw.Code, status)
		}
		return rw.Body.Bytes()
	}
	post(other, key, "/v1/hold", "", 401)
	for _, bad := range []string{"", "12", strings.ToUpper(key), key + "," + other} {
		post(token, bad, "/v1/hold", "", 400)
	}
	post(token, key, "/v1/hold", "junk", 400)
	post(token, key, "/v1/hold?q=1", "", 400)
	post(token, key, "/v1/release", "", 409)
	post(token, key, "/v1/mutations", firstCreate, 409)
	for range 2 {
		if got := string(post(token, key, "/v1/hold", "", 200)); got != "{\"held\":true,\"revision\":0}\n" {
			t.Fatal(got)
		}
	}
	raw, err := os.ReadFile(filepath.Join(root, "server.json"))
	if err != nil || strings.Contains(string(raw), key) || strings.Contains(string(raw), token) {
		t.Fatal("hold exposed plaintext or missing")
	}
	// Pairing another device must preserve the writer fence.
	second := pairFixture(t, root)["token"]
	for _, pair := range [][2]string{{token, other}, {second, key}, {second, other}} {
		post(pair[0], pair[1], "/v1/hold", "", 409)
		post(pair[0], pair[1], "/v1/release", "", 409)
		post(pair[0], pair[1], "/v1/mutations", firstCreate, 409)
	}
	post(token, "", "/v1/mutations", firstCreate, 409)
	post(second, "", "/v1/mutations", firstCreate, 409)
	if s.Status().Revision != 0 {
		t.Fatal("unexpected publication")
	}
	const route = "/v1/mutations?post=1"
	var result struct {
		drive.Receipt
		Parent, Post *drive.Entry
		Capacity     *drive.Status
	}
	for range 2 {
		if err := json.Unmarshal(post(token, key, route, firstCreate, 200), &result); err != nil {
			t.Fatal(err)
		}
		if result.Revision != 1 || result.Parent == nil || result.Post == nil || result.Capacity == nil || *result.Capacity != s.Status() {
			t.Fatalf("unexpected held post %+v", result)
		}
		for _, entry := range []*drive.Entry{result.Parent, result.Post} {
			var stat drive.Entry
			w := holdRequest(g, second, "", "GET", "/v1/stat?path="+entry.Path, "")
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &stat) != nil || !reflect.DeepEqual(*entry, stat) {
				t.Fatalf("post mismatched stat %+v vs %+v", entry, stat)
			}
		}
		if result.Parent.Path != "/" || result.Post.Path != "/first" {
			t.Fatal("incorrect projection")
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	post(token, key, "/v1/release", "", 503)
	g, s = openFixtureGateway(t, root, c)
	post(second, "", "/v1/mutations", nextCreate, 409)
	post(second, key, "/v1/hold", "", 409)
	if got := string(post(token, key, "/v1/hold", "", 200)); got != "{\"held\":true,\"revision\":1}\n" {
		t.Fatal(got)
	}
	post(token, key, route, nextCreate, 200)
	saved := result.Receipt
	var replay map[string]any
	if err := json.Unmarshal(post(token, key, route, firstCreate, 200), &replay); err != nil || len(replay) != 3 || replay["digest"] != saved.Digest || replay["revision"] != float64(1) || s.Status().Revision != 2 {
		t.Fatal("bad stale projection", replay, err)
	}
	if got := string(post(token, key, "/v1/release", "", 200)); got != "{\"released\":true}\n" {
		t.Fatal(got)
	}
	// A delayed write from a retired client cannot use the regular path.
	post(token, key, route, firstCreate, 409)
	if w := holdRequest(g, token, key, "GET", "/v1/status", ""); w.Code != 409 {
		t.Fatal("accepted stale hold header")
	}
	post(second, "", "/v1/mutations", nextCreate, 200)
	post(second, other, "/v1/hold", "", 200)
	post(token, key, "/v1/release", "", 409)
	post(second, other, "/v1/release", "", 200)
}

func TestHoldCompetingSessionsAndRevocation(t *testing.T) {
	root, c := newFixture(t)
	g, s := openFixtureGateway(t, root, c)
	auth := pairFixture(t, root)
	second := pairFixture(t, root)["token"]
	var wg sync.WaitGroup
	var granted int
	var winner string
	var mu sync.Mutex
	for i := 0; i < 8; i++ {
		key := strings.Repeat(string(rune('0'+i)), 64)
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch w := holdRequest(g, auth["token"], key, "POST", "/v1/hold", ""); w.Code {
			case 200:
				mu.Lock()
				granted++
				winner = key
				mu.Unlock()
			case 409:
			default:
				t.Error(w.Code)
			}
		}()
	}
	wg.Wait()
	if granted != 1 {
		t.Fatalf("%d grants", granted)
	}
	if err := revoke(root, auth["device"]); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	g, _ = openFixtureGateway(t, root, c)
	for _, route := range []string{"/v1/hold", "/v1/release", "/v1/mutations"} {
		if w := holdRequest(g, auth["token"], winner, "GET", "/v1/status", ""); w.Code != 401 || w.Body.Len() != 0 {
			t.Fatal("read refusal", w.Code, w.Body) // older apps look for the bare status
		}
		if w := holdRequest(g, auth["token"], winner, "POST", route, ""); w.Code != 401 || w.Body.String() != "{\"error\":\"EAUTH\"}\n" {
			t.Fatal("revoked owner admitted", w.Code)
		}
		if w := holdRequest(g, second, winner, "POST", route, ""); w.Code != 409 {
			t.Fatal("revocation handed off key", w.Code)
		}
	}
	if w := holdRequest(g, second, "", "POST", "/v1/mutations", firstCreate); w.Code != 409 || w.Body.String() != "{\"error\":\"EHELD\"}\n" {
		t.Fatal("revocation freed store", w.Code)
	}
}

type pausedStore struct {
	*drive.Store
	started, proceed chan struct{}
}

func (s pausedStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	close(s.started)
	<-s.proceed
	s.Store.ServeHTTP(w, r)
}

func TestHoldDrainsPublicationBeforeHandoff(t *testing.T) {
	root, c := newFixture(t)
	g, s := openFixtureGateway(t, root, c)
	token, key := pairFixture(t, root)["token"], strings.Repeat("f", 64)
	for _, step := range []struct{ header, body, route, expected string }{
		{"", firstCreate, "/v1/hold", "{\"held\":true,\"revision\":1}\n"},
		{key, nextCreate, "/v1/release", "{\"released\":true}\n"},
	} {
		gate := pausedStore{s, make(chan struct{}), make(chan struct{})}
		g.handler = gate
		writer := make(chan int, 1)
		go func() { writer <- holdRequest(g, token, step.header, "POST", "/v1/mutations", step.body).Code }()
		select {
		case <-gate.started:
		case <-time.After(time.Second):
			t.Fatal("write not admitted")
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- holdRequest(g, token, key, "POST", step.route, "") }()
		select {
		case <-done:
			close(gate.proceed)
			t.Fatal("change passed admitted write")
		case <-time.After(30 * time.Millisecond):
		}
		close(gate.proceed)
		if code := <-writer; code != 200 {
			t.Fatal(code)
		}
		if w := <-done; w.Code != 200 || w.Body.String() != step.expected {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}

func TestHoldMalformedConfigFailsClosed(t *testing.T) {
	root, c := newFixture(t)
	g, _ := openFixtureGateway(t, root, c)
	token := pairFixture(t, root)["token"]
	key := strings.Repeat("d", 64)
	if w := holdRequest(g, token, key, "POST", "/v1/hold", ""); w.Code != 200 {
		t.Fatal(w.Code)
	}
	active, err := readConfig(root)
	if err != nil || active.Format != 2 || len(active.HoldHash) != 64 {
		t.Fatal("missing hold format")
	}
	for _, tc := range []struct {
		v int
		h string
	}{{1, active.HoldHash}, {2, ""}, {2, "not-a-digest"}, {3, active.HoldHash}} {
		changed := active
		changed.Format, changed.HoldHash = tc.v, tc.h
		if err := publish(root, "server.json", changed); err != nil {
			t.Fatal(err)
		}
		if _, err := readConfig(root); err == nil {
			t.Fatal("invalid fence accepted")
		}
		if w := holdRequest(g, token, "", "POST", "/v1/mutations", firstCreate); w.Code != 503 {
			t.Fatal("invalid configuration permitted writes", w.Code)
		}
	}
}

func TestStatusCapacityRequiresAuthorization(t *testing.T) {
	root, c := newFixture(t)
	g, store := openFixtureGateway(t, root, c)
	pair := pairFixture(t, root)
	for _, path := range []string{"/v1/status", "/v1/watch?revision=0&timeoutMs=1"} {
		resp := holdRequest(g, pair["token"], "", http.MethodGet, path, "")
		var status struct {
			drive.Status
			ServerAvailableBytes *uint64 `json:"serverAvailableBytes"`
		}
		if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &status) != nil || status.Status != store.Status() || status.ServerAvailableBytes == nil {
			t.Fatalf("missing capacity on %s, status %d", path, resp.Code)
		}
	}
	if err := revoke(root, pair["device"]); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", pair["token"]} {
		resp := holdRequest(g, token, "", http.MethodGet, "/v1/status", "")
		if resp.Code != 401 || strings.Contains(resp.Body.String(), "serverAvailableBytes") {
			t.Fatalf("capacity exposed to rejected client, status %d", resp.Code)
		}
	}
}

func TestTrashNeedsDeviceAndFreeDrive(t *testing.T) {
	root, c := newFixture(t)
	g, _ := openFixtureGateway(t, root, c)
	token, key := pairFixture(t, root)["token"], strings.Repeat("a", 64)
	const move = `{"id":"trash","expectedRevision":1,"paths":["/first"]}`
	expect := func(token, secret, method, path, body string, status int) {
		t.Helper()
		if w := holdRequest(g, token, secret, method, path, body); w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
	}
	expect(token, "", "POST", "/v1/mutations", firstCreate, 200)
	expect(strings.Repeat("b", 64), "", "POST", "/v1/trash", move, 401)
	expect(strings.Repeat("b", 64), "", "GET", "/v1/trash", "", 401)
	expect(token, key, "POST", "/v1/hold", "", 200)
	expect(token, "", "POST", "/v1/trash", move, 409)
	expect(token, "", "POST", "/v1/trash/restore", move, 409)
	expect(token, "", "GET", "/v1/trash", "", 200)
	expect(token, key, "POST", "/v1/release", "", 200)
	expect(token, "", "POST", "/v1/trash", move, 200)
}
