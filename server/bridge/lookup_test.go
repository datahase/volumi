package bridge

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
)

func TestLookupRejectsUnverifiedMiss(t *testing.T) {
	for _, tc := range []struct {
		code int
		body string
		want error
	}{
		{404, "", ErrUpstream},
		{200, `{"parent":{"path":"/","kind":"dir","inode":2}}`, ErrUpstream},
		{200, `{"parent":{"path":"/","kind":"dir","inode":2},"found":true}`, ErrUpstream},
		{400, `{"error":"ENOTDIR"}`, syscall.ENOTDIR},
	} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.code); w.Write([]byte(tc.body)) }))
		c, err := New(api.URL, "test", "test")
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Lookup(context.Background(), "/", 2, "test")
		c.Close()
		api.Close()
		if !errors.Is(err, tc.want) {
			t.Fatal(tc.code, err)
		}
	}
}
