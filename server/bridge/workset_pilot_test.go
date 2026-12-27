package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// Test-only transport faults at the adapter boundary. Never log request
// bodies, auth headers, the endpoint or the synthetic pairing credential.
type pilotTransport struct {
	base  http.RoundTripper
	phase string
	sends atomic.Int32
	lost  atomic.Bool
}

func (p *pilotTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != "POST" || r.URL.Path != "/v1/stable-mutations" {
		return p.base.RoundTrip(r)
	}
	if p.phase == "stage" {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	p.sends.Add(1)
	res, err := p.base.RoundTrip(r)
	if p.phase == "lose" && err == nil && res.StatusCode == 200 {
		defer res.Body.Close()
		raw, e := io.ReadAll(io.LimitReader(res.Body, 2048))
		var ack struct {
			Stable   bool
			Revision uint64
		}
		if e == nil && json.Unmarshal(raw, &ack) == nil && ack.Stable && ack.Revision == 1 {
			p.lost.Store(true)
		}
		return nil, errors.New("injected loss after stable response")
	}
	return res, err
}

func TestWorkingSetPilot(t *testing.T) {
	if os.Getenv("VOLUMI_ISOLATED_SET") != "yes" {
		t.Skip("explicit private fixture only")
	}
	var cfg struct {
		Phase, Endpoint, Workspace, Token, Dir string
		Leaf                                   []byte
	}
	if json.NewDecoder(io.LimitReader(os.Stdin, 16384)).Decode(&cfg) != nil || filepath.Base(cfg.Dir) != "workset" || len(cfg.Token) != 64 {
		t.Fatal("pilot input")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Second)
	defer cancel()
	c, err := NewTestTailnet(cfg.Endpoint, cfg.Workspace, cfg.Token, cfg.Leaf)
	if err != nil {
		t.Fatal("pinned client")
	}
	if cfg.Phase == "lose" {
		recovered, e := inspectPending(ctx, c, cfg.Dir)
		if e != nil || len(recovered) != 8 || c.CacheStats().Requests != 0 {
			t.Fatal("offline recovery", e)
		}
		for i := 0; i < 8; i++ {
			f := recovered[fmt.Sprintf("/unit%d", i)]
			if f.mode != 0755 || !bytes.Equal(f.bytes(), bytes.Repeat([]byte{0, 12, 255}, 1024)) {
				t.Fatal("offline content")
			}
		}
		fmt.Println("evidence offline_checked=8 requests=0")
		c, err = NewTestTailnet(cfg.Endpoint, cfg.Workspace, cfg.Token, cfg.Leaf)
		if err != nil {
			t.Fatal("reopen pinned client")
		}
	}
	transport := &pilotTransport{base: c.http.Transport, phase: cfg.Phase}
	c.http.Transport = transport
	w, err := OpenClientSet(ctx, c, cfg.Dir, false)
	if err != nil {
		t.Fatal("open", err)
	}
	defer w.Close()
	data := bytes.Repeat([]byte{0, 12, 255}, 1024)
	mode := uint32(0755)
	check := func(i int) {
		got, m, _, err := w.Local(fmt.Sprintf("/unit%d", i))
		if err != nil || m != mode || !bytes.Equal(got, data) {
			t.Fatal("content", i, err)
		}
	}
	switch cfg.Phase {
	case "stage":
		start := time.Now()
		for i := 0; i < 8; i++ {
			path := fmt.Sprintf("/unit%d", i)
			for _, e := range []LocalEdit{{Path: path, Create: true}, {Path: path, Mode: &mode}, {Path: path, Data: data}} {
				if _, err := w.Save(e); err != nil {
					t.Fatal(err)
				}
			}
			check(i)
		}
		s := w.Status()
		if s.Pending != 24 || s.Verified != 0 || s.JournalBytes == 0 {
			t.Fatal(s)
		}
		fmt.Printf("evidence stage_ms=%d pending=%d framed_bytes=%d hot_bytes=%d\n", time.Since(start).Milliseconds(), s.Pending, s.JournalBytes, s.HotBytes)
		os.Exit(42)
	case "lose":
		for i := 0; i < 8; i++ {
			check(i)
		}
		if err := w.WaitVerified(ctx, 24); err == nil || !transport.lost.Load() || transport.sends.Load() != 1 || w.Status().Pending != 24 {
			t.Fatal("loss not demonstrated")
		}
		fmt.Println("evidence recovered_before_replay=8 dropped_stable_response=1 pending=24")
	case "recover":
		start := time.Now()
		if err := w.WaitVerified(ctx, 24); err != nil {
			t.Fatal("replay", err)
		}
		if transport.sends.Load() >= 24 || w.Status().Pending != 0 || w.Status().JournalBytes != 0 {
			t.Fatal("replay count")
		}
		for i := 0; i < 8; i++ {
			check(i)
		}
		fmt.Printf("evidence verified=24 replay_ms=%d stable_posts=%d\n", time.Since(start).Milliseconds(), transport.sends.Load())
		start = time.Now()
		var group []LocalEdit
		for i := 0; i < 8; i++ {
			group = append(group, LocalEdit{Path: fmt.Sprintf("/batch%d", i), Mode: &mode, Create: true, Data: data})
		}
		receipt, err := w.Save(group...)
		if err != nil || receipt.Generation != 25 {
			t.Fatal("transaction", err)
		}
		elapsed := time.Since(start)
		if err := w.WaitVerified(ctx, 25); err != nil {
			t.Fatal("verify batch", err)
		}
		fmt.Printf("evidence batch_local_ms=%d batch_verified_ms=%d\n", elapsed.Milliseconds(), time.Since(start).Milliseconds())
	default:
		t.Fatal("unknown phase")
	}
}
