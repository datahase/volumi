package bridge

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"volumi.local/server/drive"
)

func exclusive(p string) drive.Operation {
	return drive.Operation{Kind: "create", Path: p, Mode: 0600, CreateVerifier: []byte("12345678")}
}

func TestMetadataWindow(t *testing.T) {
	ctx, g, url, dir := holdFixture(t)
	c := openHolder(t, ctx, url, dir)
	if c.EnableMetadataWindow() == nil {
		t.Fatal("unowned")
	}
	if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := c.EnableMetadataWindow(); err != nil {
		t.Fatal(err)
	}
	j := c.journal
	idle := j.metrics.idle.Load()
	e, err := c.ApplyWithPost(ctx, 0, exclusive("/a"), false)
	if err != nil || e.Version != 1 || e.Path != "/a" || e.Mode != 0600 {
		t.Fatal(e, err)
	}
	mode := uint32(0644)
	op := drive.Operation{Kind: "setattr", Path: "/a", SetMode: &mode}
	if err := c.Apply(ctx, 0, op); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	j.window.reserve = func(*os.File) error { return syscall.ENOSPC }
	if err := c.Apply(ctx, 1, op); !errors.Is(err, syscall.ENOSPC) || g.store.Status().Revision != 1 {
		t.Fatal(err)
	}
	j.window.reserve = metadataReserve
	if err := c.Apply(ctx, 1, op); err != nil {
		t.Fatal(err)
	}
	if j.metrics.idle.Load() != idle || j.window.confirmed == nil || j.window.confirmed.Revision != 2 {
		t.Fatal("unexpected checkpoint")
	}
	if err := c.Stable(ctx, 2); err != nil || !c.MetadataIdle() || j.metrics.idle.Load() != idle+1 {
		t.Fatal(err)
	}
	e, err = c.Stat(ctx, "/a")
	if err != nil || e.Mode != 0644 || e.Version != 2 {
		t.Fatal(e, err)
	}
}

func TestMetadataGroup(t *testing.T) {
	ctx, g, url, dir := holdFixture(t)
	c := openHolder(t, ctx, url, dir)
	if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
		t.Fatal(err)
	}
	ops := []drive.Operation{exclusive("/a"), exclusive("/b")}
	if c.applyExclusiveCreates(ctx, 0, ops) == nil {
		t.Fatal("default mode")
	}
	if err := c.EnableMetadataWindow(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]drive.Operation{{ops[0], ops[0]}, {ops[0], exclusive("/d/a")}, {ops[0], exclusive("/d/../b")}, {ops[0], {Kind: "write", Path: "/b"}}, make([]drive.Operation, 17)} {
		if !errors.Is(c.applyExclusiveCreates(ctx, 0, bad), os.ErrInvalid) {
			t.Fatal("invalid batch")
		}
	}
	if err := c.applyExclusiveCreates(ctx, 0, ops); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c = openHolder(t, ctx, url, dir)
	if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if c.journal.current.State != "pending" || c.journal.window != nil {
		t.Fatal("lost intent")
	}
	if err := c.Reconcile(ctx, false); err != nil || g.store.Status().Revision != 1 {
		t.Fatal(err)
	}
	for _, op := range ops {
		e, err := c.Stat(ctx, op.Path)
		if err != nil || e.Version != 1 || e.Mode != 0600 || e.Size != 0 || !bytes.Equal(e.CreateVerifier, op.CreateVerifier) {
			t.Fatal(e, err)
		}
	}
	if err := c.EnableMetadataWindow(); err != nil {
		t.Fatal(err)
	}
	if c.applyExclusiveCreates(ctx, 1, []drive.Operation{exclusive("/c"), ops[1]}) == nil || g.store.Status().Revision != 1 {
		t.Fatal("collision")
	}
	if _, err := c.Stat(ctx, "/c"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial", err)
	}
}

func TestMetadataLostAck(t *testing.T) {
	ctx, g, url, dir := holdFixture(t)
	forURL := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/mutations" && r.Method == "POST" && g.store.Status().Revision == 0 {
			capture := httptest.NewRecorder()
			g.ServeHTTP(capture, r)
			w.WriteHeader(503)
			w.Write([]byte(`{"error":"EINVAL"}`))
			return
		}
		g.ServeHTTP(w, r)
	}))
	defer forURL.Close()
	url = forURL.URL
	c := openHolder(t, ctx, url, dir)
	if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := c.EnableMetadataWindow(); err != nil {
		t.Fatal(err)
	}
	if err := c.Apply(ctx, 0, exclusive("/a")); !errors.Is(err, ErrPending) || c.MetadataIdle() || g.store.Status().Revision != 1 {
		t.Fatal(err)
	}
	if c.Apply(ctx, 1, exclusive("/b")) == nil {
		t.Fatal("overwrite")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c = openHolder(t, ctx, url, dir)
	if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := c.Reconcile(ctx, false); err != nil || g.store.Status().Revision != 1 {
		t.Fatal(err)
	}
	if err := c.EnableMetadataWindow(); err != nil {
		t.Fatal(err)
	}
	if err := c.Apply(ctx, 1, exclusive("/b")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "request"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(c.Apply(ctx, 2, exclusive("/c")), ErrJournal) || g.store.Status().Revision != 2 {
		t.Fatal("corrupt")
	}
}

func TestMetadataLatency(t *testing.T) {
	for _, size := range []int{1, 8} {
		ctx, g, _, dir := holdFixture(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/mutations" {
				time.Sleep(20 * time.Millisecond)
			}
			g.ServeHTTP(w, r)
		}))
		defer srv.Close()
		c := openHolder(t, ctx, srv.URL, dir)
		if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
			t.Fatal(err)
		}
		if err := c.EnableMetadataWindow(); err != nil {
			t.Fatal(err)
		}
		var ops []drive.Operation
		for _, p := range []string{"/a", "/b", "/c", "/d", "/e", "/f", "/g", "/h"} {
			ops = append(ops, exclusive(p))
		}
		start := time.Now()
		if size == 1 {
			for i, op := range ops {
				if err := c.Apply(ctx, uint64(i), op); err != nil {
					t.Fatal(err)
				}
			}
		} else if err := c.applyExclusiveCreates(ctx, 0, ops); err != nil {
			t.Fatal(err)
		}
		if err := c.Stable(ctx, uint64(8/size)); err != nil {
			t.Fatal(err)
		}
		t.Log("group", size, "elapsed", time.Since(start), "revision", g.store.Status().Revision)
		for _, op := range ops {
			if e, err := c.Stat(ctx, op.Path); err != nil || e.Mode != 0600 || e.Size != 0 || !bytes.Equal(e.CreateVerifier, op.CreateVerifier) {
				t.Fatal(e, err)
			}
		}
	}
}

func TestRejectOnlyCompletePostFailure(t *testing.T) {
	for _, raw := range []string{`{"error":"EINVAL"}{}`, `{"error":"EIO","error":"EINVAL"}`, `{"error":"EINVAL","other":1}`, `{"error":"EINVAL"}` + string(bytes.Repeat([]byte{' '}, 1024))} {
		if postFailure(400, bytes.NewBufferString(raw)) != ErrUpstream {
			t.Fatal("ambiguous rejection")
		}
	}
	for code, reason := range map[int]string{400: "EINVAL", 403: "EPERM", 404: "ENOENT", 409: "EEXIST", 413: "EFBIG", 507: "ENOSPC"} {
		data := []byte(`{"error":"` + reason + `"}` + "\n")
		if !errors.Is(postFailure(code, bytes.NewReader(data)), errRejected) || postFailure(503, bytes.NewReader(data)) != ErrUpstream {
			t.Fatal(code)
		}
	}
	// Only the server's own word for a missing path says so.
	for _, c := range []struct {
		code int
		body string
		gone bool
	}{
		{404, `{"error":"ENOENT"}`, true}, {404, `{"error":"ENOATTR"}`, false}, {404, `404 page not found`, false}, {404, ``, false},
		{400, `{"error":"ENOENT"}`, false}, {400, `{"error":"ENOTDIR"}`, false}, {401, `{"error":"EAUTH"}`, false},
		{403, `{"error":"EACCES"}`, false}, {403, `{"error":"EPERM"}`, false}, {409, `{"error":"ESTALE"}`, false},
		{409, `{"error":"EIDREUSE"}`, false}, {409, `{"error":"EHELD"}`, false}, {409, `{"error":"EEXIST"}`, false},
		{500, `{"error":"EIO"}`, false}, {503, `{"error":"ENOENT"}`, false}, {507, `{"error":"ENOSPC"}`, false},
	} {
		if err := postFailure(c.code, bytes.NewBufferString(c.body)); errors.Is(err, os.ErrNotExist) != c.gone || c.gone && !Rejected(err) {
			t.Fatal(c.code, c.body, err)
		}
	}
}
func (c *Client) applyExclusiveCreates(ctx context.Context, rev uint64, ops []drive.Operation) error {
	if !metadataGroup(ops) {
		return os.ErrInvalid
	}
	return c.apply(ctx, rev, ops, false, nil)
}

func TestMetadataReceiptOnly(t *testing.T) {
	for _, offline := range []bool{false, true} {
		ctx, g, _, dir := holdFixture(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/mutations" {
				r.URL.RawQuery = ""
			}
			if r.URL.Path == "/v1/stat" && offline {
				w.WriteHeader(503)
				return
			}
			g.ServeHTTP(w, r)
		}))
		defer server.Close()
		c := openHolder(t, ctx, server.URL, dir)
		if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
			t.Fatal(err)
		}
		if err := c.EnableMetadataWindow(); err != nil {
			t.Fatal(err)
		}
		ops := []drive.Operation{exclusive("/one"), exclusive("/two")}
		posts, err := c.ExclusivePosts(ctx, 0, ops)
		if g.store.Status().Revision != 1 {
			t.Fatal("not committed")
		}
		if offline {
			if !errors.Is(err, ErrPending) || c.MetadataIdle() || c.journal.current.State != "pending" || c.journal.window.confirmed != nil {
				t.Fatal("uncertain projection", err)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			c = openHolder(t, ctx, server.URL, dir)
			if _, err := c.AcquireDurableHold(ctx, dir); err != nil {
				t.Fatal(err)
			}
			if err := c.Reconcile(ctx, false); err != nil || g.store.Status().Revision != 1 {
				t.Fatal(err)
			}
		} else if err != nil || len(posts) != 2 || posts[0].Path != "/one" || posts[1].Path != "/two" || posts[0].Version != 1 || posts[1].Version != 1 || !c.MetadataIdle() {
			t.Fatal(posts, err)
		}
	}
}
