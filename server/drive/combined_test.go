package drive

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"syscall"
	"testing"
)

func TestStableMutationFailureBoundaries(t *testing.T) {
	for _, point := range []string{"stable-blob", "stable-catalog", "stable-directory"} {
		for _, fault := range []syscall.Errno{syscall.EIO, syscall.ENOSPC} {
			t.Run(point+"/"+fault.Error(), func(t *testing.T) {
				s := fixture(t)
				body := mutation("seed", 0, Operation{Kind: "create", Path: "/x", Data: []byte("abc")})
				send := func(held bool) *httptest.ResponseRecorder {
					req := httptest.NewRequest("POST", "/v1/stable-mutations", bytes.NewReader(body))
					if held {
						req.Header.Set("X-Volumi-Hold", "test")
					}
					w := httptest.NewRecorder()
					s.ServeHTTP(w, req)
					return w
				}
				if send(false).Code == 200 || s.Status().Revision != 0 {
					t.Fatal("missing hold")
				}
				seen := false
				s.fault = func(stage string) error {
					if stage == point {
						seen = true
						return fault
					}
					return nil
				}
				if w := send(true); !seen || w.Code == 200 || bytes.Contains(w.Body.Bytes(), []byte(`"stable":true`)) {
					t.Fatal("false receipt", w.Code)
				}
				if send(true).Code == 200 || !s.frozen {
					t.Fatal("fence")
				}
				s = reopen(t, s)
				exact(t, s, "/x", []byte("abc"))
				w := send(true)
				var r StableReceipt
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil || !r.Stable || r.ID != "seed" || r.Digest != digest(body) || r.Revision != 1 || s.Status().Revision != 1 {
					t.Fatal("retry", w.Code, r)
				}
				check[Receipt](t, s, mutations, mutation("later", 1, Operation{Kind: "create", Path: "/later"}))
				if send(true).Code != 409 || s.Status().Revision != 2 {
					t.Fatal("superseded")
				}
			})
		}
	}
}
