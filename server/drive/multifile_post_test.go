package drive

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHeldSmallWriteProjection(t *testing.T) {
	s := journalFixture(t)
	check[Receipt](t, s, mutations, mutation("seed", 0, Operation{Kind: "create", Path: "/a"}, Operation{Kind: "create", Path: "/b"}))
	raw := mutation("pair", 1, Operation{Kind: "write", Path: "/a", Data: []byte("hello")}, Operation{Kind: "write", Path: "/b", Data: []byte("y"), Offset: 3})
	run := func(held bool, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, mutations+"?post=1", bytes.NewReader(raw))
		if held {
			req.Header.Set("X-Volumi-Hold", "synthetic")
		}
		rr := httptest.NewRecorder()
		s.ServeHTTP(rr, req)
		var result struct {
			Receipt
			Posts []Entry
		}
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &result) != nil || len(result.Posts) != want || result.Digest != digest(raw) || result.Revision != 2 {
			t.Fatal(rr.Code, rr.Body.String())
		}
		for i, got := range result.Posts {
			if got.Inode < 2 || got.Path != []string{"/a", "/b"}[i] || got.Version != 2 || got.Size != []int64{5, 4}[i] || got.Xattrs != nil {
				t.Fatal(got)
			}
		}
	}
	run(true, 2)
	run(false, 0)
	run(true, 2)
	check[Receipt](t, s, mutations, mutation("later", 2, Operation{Kind: "truncate", Path: "/a", Size: 2}))
	run(true, 0)
	exact(t, s, "/a", []byte("he"))
	exact(t, s, "/b", []byte{0, 0, 0, 'y'})
}
