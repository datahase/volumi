package bridge

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"volumi.local/server/drive"
)

// A directory longer than one page, names that need escaping, and a server
// that knows neither pages nor name filters. The result must be the same.
func TestWorksetListingPages(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprint("old=", old), func(t *testing.T) {
			_, g, _, dir := holdFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			var most atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if n := int64(len(r.URL.RawQuery)); r.URL.Path == "/v1/list" && n > most.Load() {
					most.Store(n)
				}
				if q := r.URL.Query(); old && r.URL.Path == "/v1/list" {
					for _, name := range []string{"limit", "after", "names"} {
						q.Del(name)
					}
					r.URL.RawQuery = q.Encode()
				} else if old && r.URL.Path == "/v1/status" {
					reply := httptest.NewRecorder()
					r.Header.Del("Accept-Encoding")
					g.ServeHTTP(reply, r)
					w.WriteHeader(reply.Code)
					fmt.Fprint(w, strings.Replace(reply.Body.String(), `,"maxNames":131072`, "", 1))
					return
				}
				g.ServeHTTP(w, r)
			}))
			defer srv.Close()
			w := openSet(t, ctx, srv.URL, dir)
			if want := map[bool]int{false: maxNames - maxNames/64, true: 32256}[old]; w.maxNames != want {
				t.Fatal("name limit", w.maxNames)
			}
			// Exactly one page, and more than two.
			var want []string
			for i := range drive.MaxListPage + 1200 {
				name := fmt.Sprintf("/exact/%04d", i)
				if i >= drive.MaxListPage {
					name = fmt.Sprintf("/more/%s & ü+%%2F %d", strings.Repeat("日本", i%20), i)
				}
				want = append(want, name)
			}
			for _, d := range []string{"/exact", "/more"} {
				if _, err := w.StageChange(drive.Operation{Kind: "mkdir", Path: d, Mode: 0700}); err != nil {
					t.Fatal(err)
				}
			}
			for _, p := range want {
				if _, err := w.StageSave(LocalEdit{Path: p, Create: true}); err != nil {
					t.Fatal(p, err)
				}
			}
			if err := w.WaitVerified(ctx, w.Staged()); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			w = openSet(t, ctx, srv.URL, dir)
			defer w.Close()
			var got []string
			for _, d := range []string{"/exact", "/more"} {
				for _, e := range w.List(d) {
					got = append(got, e.Path)
				}
			}
			sort.Strings(want)
			sort.Strings(got)
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Fatal("names", len(got), len(want))
			}
			if most.Load() > 6<<10 {
				t.Fatal("query too long for the server's header limit", most.Load())
			}
		})
	}
}

// More names than the old limit of 32,768, through the journal and back.
func TestWorksetManyNames(t *testing.T) {
	if testing.Short() {
		t.Skip("creates 45,000 files")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	srv, dir := newRestartable(t), privatePath(t)
	w := openSet(t, ctx, srv.url(), dir)
	const dirs, each = 90, 500
	begin := time.Now()
	for d := range dirs {
		if _, err := w.StageChange(drive.Operation{Kind: "mkdir", Path: fmt.Sprint("/d", d), Mode: 0700}); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < each; f += maxFrameEdits {
			var edits []LocalEdit
			for i := f; i < min(each, f+maxFrameEdits); i++ {
				edits = append(edits, LocalEdit{Path: fmt.Sprintf("/d%d/f%d", d, i), Create: true, Data: []byte("x")})
			}
			if _, err := w.StageSave(edits...); err != nil {
				t.Fatal(err)
			}
		}
	}
	local := time.Since(begin)
	if err := w.WaitVerified(ctx, w.Staged()); err != nil {
		t.Fatal(err)
	}
	synced := time.Since(begin)
	some, _ := w.Stat("/d7/f77")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	begin = time.Now()
	w = openSet(t, ctx, srv.url(), dir)
	defer w.Close()
	if again, err := w.Stat("/d7/f77"); err != nil || again.Inode != some.Inode || w.names != dirs*(each+1)+1 {
		t.Fatal(err, again.Inode, some.Inode, w.names)
	}
	t.Logf("%d names: local %v, synced %v, reopened in %v", w.names, local, synced, time.Since(begin))
}
