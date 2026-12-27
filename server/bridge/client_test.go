package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"volumi.local/server/drive"
)

func TestLostReceipt(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("corrupt=%t", corrupt), func(t *testing.T) {
			var receipt drive.Receipt
			writes := 0
			lookups := 0
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" && r.URL.Path == "/v1/mutations" {
					writes++
					raw, err := io.ReadAll(r.Body)
					var m drive.Mutation
					if err != nil || json.Unmarshal(raw, &m) != nil {
						t.Error("invalid body")
						w.WriteHeader(400)
						return
					}
					receipt = drive.Receipt{ID: m.ID, Revision: m.ExpectedRevision + 1, Digest: fmt.Sprintf("%x", sha256.Sum256(raw))}
					w.WriteHeader(503)
					return
				}
				if r.Method != "GET" || r.URL.Path != "/v1/mutations/"+receipt.ID {
					t.Error("unexpected resolution request")
					w.WriteHeader(404)
					return
				}
				lookups++
				if corrupt {
					receipt.Digest = "wrong"
				}
				json.NewEncoder(w).Encode(receipt)
			}))
			defer api.Close()
			c, err := New(api.URL, "workspace", "synthetic")
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Open(context.Background(), privatePath(t), false); err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			err = c.Apply(context.Background(), 7, drive.Operation{Kind: "create", Path: "/sample", Data: []byte("data")})
			if (corrupt && !errors.Is(err, ErrUpstream)) || (!corrupt && err != nil) || writes != 1 || lookups != 1 {
				t.Fatalf("writes=%d lookups=%d error=%v", writes, lookups, err)
			}
		})
	}
}

func TestMalformedRange(t *testing.T) {
	for _, result := range []drive.Range{
		{Data: []byte("bad"), Hash: "wrong", Version: 2, EOF: true},
		{Data: []byte("bad"), Hash: fmt.Sprintf("%x", sha256.Sum256([]byte("bad"))), Version: 1, EOF: true},
		{Data: []byte("bad"), Hash: fmt.Sprintf("%x", sha256.Sum256([]byte("bad"))), Version: 2, EOF: false},
	} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(result) }))
		c, err := New(api.URL, "workspace", "synthetic")
		if err != nil {
			t.Fatal(err)
		}
		data, err := c.Read(context.Background(), drive.Entry{Path: "/sample", Version: 2, Size: 3}, 0, 3)
		api.Close()
		if !errors.Is(err, ErrUpstream) || data != nil {
			t.Fatal("malformed data was returned")
		}
	}
}
