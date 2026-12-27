package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"volumi.local/server/drive"
)

func TestWatchRevisionAndRevoke(t *testing.T) {
	root, c := newFixture(t)
	store, err := drive.OpenExisting(filepath.Join(root, "store"), c.Quota)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	code, err := createCode(root)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := exchange(root, code)
	if err != nil {
		t.Fatal(err)
	}
	subscribed := make(chan struct{}, 1)
	g := gateway{root: root, workspace: c.Workspace, handler: store, watches: make(chan struct{}, 1), active: make(chan struct{}, 1),
		watchRevision: func(revision uint64) <-chan struct{} {
			ch := store.WatchRevision(revision)
			if ch != nil {
				subscribed <- struct{}{}
			}
			return ch
		}}
	request := func(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+auth["token"])
		req.Header.Set("X-Volumi-Workspace", c.Workspace)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		return w
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := func(rev int) <-chan *httptest.ResponseRecorder {
		out := make(chan *httptest.ResponseRecorder, 1)
		go func() { out <- request(ctx, "GET", fmt.Sprintf("/v1/watch?revision=%d", rev), "") }()
		select {
		case <-subscribed:
		case <-ctx.Done():
			t.Fatal("watch never subscribed")
		}
		return out
	}
	status := func(w *httptest.ResponseRecorder, want uint64) {
		t.Helper()
		var result drive.Status
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Revision != want || result.Quota != c.Quota {
			t.Fatalf("watch returned %d: %s", w.Code, w.Body)
		}
	}
	for _, q := range []string{"", "revision=0&revision=1", "revision=-1", "revision=0&timeoutMs=20001", "revision=0&timeoutMs=0"} {
		if w := request(ctx, "GET", "/v1/watch?"+q, ""); w.Code != 400 {
			t.Fatal(q, w.Code)
		}
	}
	out := start(0)
	if w := request(ctx, "GET", "/v1/watch?revision=0", ""); w.Code != 503 {
		t.Fatal("watch limit", w.Code)
	}
	w := request(ctx, "POST", "/v1/mutations", `{"id":"create","expectedRevision":0,"ops":[{"kind":"create","path":"/file","mode":384}]}`)
	if w.Code != 200 {
		t.Fatalf("write blocked by watcher: %s", w.Body)
	}
	status(<-out, 1)
	status(request(ctx, "GET", "/v1/watch?revision=0", ""), 1)
	status(request(ctx, "GET", "/v1/watch?revision=1&timeoutMs=5", ""), 1)
	<-subscribed
	out = start(1)
	if err := revoke(root, auth["device"]); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	denied := <-out
	if denied.Code != 401 || denied.Body.Len() != 0 {
		t.Fatal("status returned after revoke", denied.Code)
	}
	if w := request(ctx, "GET", "/v1/watch?revision=0", ""); w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestParentMonitor(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchParent(ctx, os.Getppid(), cancel)
	select {
	case <-ctx.Done():
		t.Fatal("live parent rejected")
	case <-time.After(300 * time.Millisecond):
	}
	go watchParent(ctx, -1, cancel)
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("did not cancel on changed parent")
	}
	if err := run([]string{"serve", "--parent-pid", "-1", "--data-dir", t.TempDir()}); err == nil || !strings.Contains(err.Error(), "direct parent") {
		t.Fatal("invalid parent pid accepted", err)
	}
}

// An intermediary exits only once the child has verified its original parent.
// The monitor must see Darwin/Linux reparent the child, without relying on
// signals or polling the existence of a potentially recycled PID.
func TestMonitorReparenting(t *testing.T) {
	if role := os.Getenv("VOLUMI_WATCH_HELPER"); role != "" {
		if role == "child" {
			parent, err := strconv.Atoi(os.Getenv("VOLUMI_WATCH_EXPECTED_PID"))
			if err != nil || parent != os.Getppid() {
				t.Fatal("original parent missing")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			go watchParent(ctx, parent, cancel)
			fmt.Println("ready")
			<-ctx.Done()
			if ctx.Err() != context.Canceled || os.Getppid() == parent {
				t.Fatal("monitor did not detect reparenting")
			}
			fmt.Println("reparented")
			return
		}
		if role != "owner" {
			t.Fatal("unknown helper role")
		}
		child := exec.Command(os.Args[0], "-test.run=^TestMonitorReparenting$")
		child.Env = append(os.Environ(), "VOLUMI_WATCH_HELPER=child", fmt.Sprintf("VOLUMI_WATCH_EXPECTED_PID=%d", os.Getpid()))
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		// The outer test closes stdin after observing the child's readiness.
		_, _ = os.Stdin.Read(make([]byte, 1))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	owner := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMonitorReparenting$")
	owner.Env = append(os.Environ(), "VOLUMI_WATCH_HELPER=owner")
	input, err := owner.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := owner.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	owner.Stderr = os.Stderr
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	scanner := bufio.NewScanner(output)
	ready, reparented := false, false
	for scanner.Scan() {
		switch scanner.Text() {
		case "ready":
			ready = true
			if err := input.Close(); err != nil {
				t.Fatal(err)
			}
		case "reparented":
			reparented = true
		}
	}
	if err := owner.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if !ready || !reparented {
		t.Fatalf("ready=%t reparented=%t", ready, reparented)
	}
}
