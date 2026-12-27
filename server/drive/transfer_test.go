package drive

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// Contents in listings are bounded, and never bypass the read permission.
// Compressed requests obey the same limit as plain ones.
func TestTransfers(t *testing.T) {
	s, err := CreateJournal(filepath.Join(t.TempDir(), "store"), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	post := func(body []byte, packed bool) *httptest.ResponseRecorder {
		if packed {
			var z bytes.Buffer
			w := gzip.NewWriter(&z)
			w.Write(body)
			w.Close()
			body = z.Bytes()
		}
		r := httptest.NewRequest("POST", "/v1/mutations", bytes.NewReader(body))
		if packed {
			r.Header.Set("Content-Encoding", "gzip")
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		return rec
	}
	revision := uint64(0)
	create := func(name string, mode uint32, size int) {
		t.Helper()
		m := Mutation{ID: name, ExpectedRevision: revision, Ops: []Operation{{Kind: "create", Path: "/" + name, SetMode: &mode, Data: bytes.Repeat([]byte("x"), size)}}}
		body, _ := json.Marshal(m)
		if rec := post(body, revision%2 == 0); rec.Code != 200 || rec.Header().Get(SyncedHeader) != "1" {
			t.Fatal(name, rec.Code, rec.Body)
		}
		revision++
	}
	create("a", 0644, 10)
	create("hidden", 0200, 10)
	create("large", 0644, MaxListFile+1)
	names := "a/hidden/large/missing"
	for i := range 17 { // 16 of them fill the page
		name := "m" + string(rune('a'+i))
		create(name, 0644, MaxListFile)
		names += "/" + name
	}
	get := func(url, accept string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", url, nil)
		r.Header.Set("Accept-Encoding", accept)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		if rec.Code != 200 {
			t.Fatal(url, rec.Code, rec.Body)
		}
		return rec
	}
	var page struct {
		Entries []struct {
			Path string
			Data []byte
		}
	}
	rec := get("/v1/list?path=/&data=1&names="+names, "gzip")
	z, err := gzip.NewReader(rec.Body)
	if err != nil || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(z)
	if err != nil || json.Unmarshal(raw, &page) != nil || len(page.Entries) != 20 {
		t.Fatal(err, len(page.Entries))
	}
	total := 0
	for _, e := range page.Entries {
		total += len(e.Data)
		if (e.Path == "/hidden" || e.Path == "/large") && e.Data != nil || e.Path == "/a" && len(e.Data) != 10 {
			t.Fatal(e.Path, len(e.Data))
		}
	}
	if total > maxListData || total < maxListData-MaxListFile {
		t.Fatal("total ", total)
	}
	for _, url := range []string{"/v1/list?path=/&data=1", "/v1/list?path=/&names=a"} {
		if rec := get(url, ""); bytes.Contains(rec.Body.Bytes(), []byte(`"data"`)) || rec.Header().Get("Content-Encoding") != "" {
			t.Fatal("contents nobody asked for: ", url)
		}
	}
	before := s.Status().Revision
	mode := uint32(0644)
	bomb, _ := json.Marshal(Mutation{ID: "bomb", ExpectedRevision: revision, Ops: []Operation{{Kind: "create", Path: "/bomb", SetMode: &mode}}})
	if rec := post(append(bytes.Repeat([]byte(" "), maxRequest), bomb...), true); rec.Code != http.StatusBadRequest {
		t.Fatal("a small request grew past the limit: ", rec.Code)
	}
	r := httptest.NewRequest("POST", "/v1/mutations", bytes.NewReader([]byte("not gzip")))
	r.Header.Set("Content-Encoding", "gzip")
	rec = httptest.NewRecorder()
	if s.ServeHTTP(rec, r); rec.Code != http.StatusBadRequest || s.Status().Revision != before {
		t.Fatal(rec.Code)
	}
}
