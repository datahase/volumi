package drive

import (
	"bytes"
	"errors"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// Clients drop their only copy of a change when a receipt says it is synced.
// No format may say so when any write, sync or rename on the way failed.
func TestSyncedReceipt(t *testing.T) {
	markers := func(root string, quota int64) (*Store, error) {
		return openStoreFormat(root, quota, true, markerFormat)
	}
	for name, create := range map[string]func(string, int64) (*Store, error){
		"plain": Open, "journal": CreateJournal, "marker": markers, "paged": CreatePaged, "indexed": CreateIndexed,
	} {
		t.Run(name, func(t *testing.T) {
			data := make([]byte, 200<<10) // inline and separate blocks
			rand.New(rand.NewSource(1)).Read(data)
			send := func(s *Store, method, route string, body []byte) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				s.ServeHTTP(w, httptest.NewRequest(method, route, bytes.NewReader(body)))
				return w
			}
			body := mutation("a", 0, Operation{Kind: "create", Path: "/a", Data: data}, Operation{Kind: "create", Path: "/b", Data: []byte("small")})
			try := func(fail int) (stages []string, w *httptest.ResponseRecorder, s *Store, root string) {
				root = filepath.Join(t.TempDir(), "store")
				s, err := create(root, 8<<20)
				if err != nil {
					t.Fatal(err)
				}
				s.serialBarrier = true // faults in a fixed order
				s.fault = func(stage string) error {
					stages = append(stages, stage)
					if len(stages)-1 == fail {
						return errors.New("disk")
					}
					return nil
				}
				w = send(s, "POST", "/v1/mutations", body)
				return stages, w, s, root
			}
			clean, w, s, root := try(-1)
			s.fault = nil
			if w.Code != 200 || w.Header().Get(SyncedHeader) != "1" {
				t.Fatal("no synced receipt", w.Code, w.Header())
			}
			s.Close()
			s, err := OpenExisting(root, 8<<20)
			if err != nil {
				t.Fatal(err)
			}
			if w := send(s, "GET", "/v1/mutations/a", nil); w.Code != 200 || w.Header().Get(SyncedHeader) != "1" {
				t.Fatal("receipt found again", w.Code, w.Header())
			}
			if w := send(s, "GET", "/v1/status", nil); w.Header().Get(SyncedHeader) != "" {
				t.Fatal("not a receipt")
			}
			s.Close()
			for fail := range clean {
				seen, w, s, _ := try(fail)
				s.Close()
				if len(seen) <= fail {
					continue // which data goes inline varies, this run had fewer steps
				}
				if w.Code < 500 && w.Code != http.StatusInsufficientStorage || w.Header().Get(SyncedHeader) != "" {
					t.Fatal("receipt after a failure", seen[fail], w.Code)
				}
			}
			t.Log(clean)
			if len(clean) < 4 {
				t.Fatal("too few faults tried")
			}
		})
	}
}
