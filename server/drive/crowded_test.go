package drive

import (
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A few megabytes of empty array members must not become hundreds of megabytes
// of decoded operations.
func TestCrowdedBody(t *testing.T) {
	s, err := CreateJournal(filepath.Join(t.TempDir(), "store"), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	post := func(body string) int {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("POST", "/v1/mutations", strings.NewReader(body)))
		return w.Code
	}
	for _, item := range []string{"{},", "null,", "1,"} {
		body := `{"id":"a","ops":[` + strings.Repeat(item, 7<<20/len(item)) + item[:len(item)-1] + "]}"
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		code := post(body)
		runtime.ReadMemStats(&after)
		if grew := (after.TotalAlloc - before.TotalAlloc) >> 20; code != 400 || grew > 64 {
			t.Errorf("%s status %d allocated %d MiB", item, code, grew)
		}
	}
	// Commas and quotes inside of names do not count.
	name := strings.Repeat(`,\"`, 80)
	if code := post(`{"id":"b","ops":[{"kind":"create","path":"/` + name + `","data":"QUJD"}]}`); code != 200 {
		t.Fatal(code)
	}
	many := strings.Repeat(`,{"kind":"setxattr","path":"/x","key":"k,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,,","data":"QQ=="}`, 63)
	if code := post(`{"id":"c","expectedRevision":1,"ops":[{"kind":"create","path":"/x"}` + many + "]}"); code != 200 {
		t.Fatal(code)
	}
}
