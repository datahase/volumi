package bridge

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMalformedInspectionCapacity(t *testing.T) {
	for _, cap := range []string{
		"null", "{}", `{"revision":0,"used":3,"quota":5}`, `{"revision":1,"used":-1,"quota":5}`,
		`{"revision":1,"used":6,"quota":5}`, `{"revision":1,"used":0,"quota":0}`, `{"revision":1,"quota":5}`,
		`{"used":0,"quota":5}`, `{"revision":1,"used":0}`,
	} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"revision":1,"matched":true,"found":false,"entry":{"inode":2,"kind":"dir","path":"/","links":2},"capacity":` + cap + "}"))
		}))
		c, err := New(api.URL, "test", "ephemeral")
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.InspectCapacity(context.Background(), "/", 2)
		c.Close()
		api.Close()
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("accepted %s", cap)
		}
	}
}
