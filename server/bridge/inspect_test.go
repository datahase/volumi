package bridge

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestInspectionScope(t *testing.T) {
	const endpoint = "https://100.84.9.3:9443"
	_, leaf := localLeaf(t, "")
	c, err := NewTestTailnet(endpoint, "fixture", "synthetic", leaf)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	normal, err := New(endpoint, "fixture", "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	defer normal.Close()
	if !c.UsesInspection() || normal.UsesInspection() {
		t.Fatal("wrong inspection scope")
	}
}

func TestMalformedInspection(t *testing.T) {
	for _, raw := range []string{
		`{}`,
		`{"revision":4,"matched":true,"found":false}`,
		`{"revision":4,"matched":false,"found":true}`,
		`{"revision":4,"matched":true,"found":false,"entry":{"inode":3,"kind":"dir","path":"/","links":2}}`,
		`{"revision":4,"matched":true,"found":true,"entry":{"inode":2,"kind":"dir","path":"/","links":2},"child":{"inode":3,"kind":"file","path":"/other","links":1}}`,
		`{"revision":4,"matched":true,"found":false,"entry":{"inode":2,"kind":"dir","path":"/","version":5,"links":2}}`,
	} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(raw)) }))
		c, err := New(api.URL, "fixture", "synthetic")
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Inspect(context.Background(), "/", 2, "child")
		c.Close()
		api.Close()
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("accepted %s", raw)
		}
	}
}
