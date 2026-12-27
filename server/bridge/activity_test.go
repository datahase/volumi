package bridge

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"volumi.local/server/drive"
)

func TestMountedStatsDuringUncertainWrite(t *testing.T) {
	started := make(chan struct{}, 1)
	done := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			started <- struct{}{}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
		}
		w.WriteHeader(503)
	}))
	defer api.Close()
	c, err := New(api.URL, "fixture", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()
	if err = c.Open(ctx, privatePath(t), false); err != nil {
		t.Fatal(err)
	}
	if s := c.MountedStats(); s.State != "idle" || s.Limit != 16<<20 || s.Trim != 12<<20 {
		t.Fatal(s)
	}
	ch := make(chan error, 1)
	go func() {
		ch <- c.Apply(ctx, 0, drive.Operation{Kind: "create", Path: "/sample", Data: []byte("payload")})
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("no post")
	}
	sending := c.MountedStats()
	close(done)
	if err = <-ch; !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	pending := c.MountedStats()
	if sending.State != "sending" || sending.ID != "" || sending.RequestBytes < 7 || pending.State != "pending" || pending.ID == "" || pending.RequestBytes != sending.RequestBytes {
		t.Fatal(sending, pending)
	}
	if err = c.Stable(ctx, 0); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
}
