package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// Lose the first POST before storage. Only an exact, explicitly confirmed
// journal entry may be replayed. Exercise the helper without any mount.
func TestRecoveryApproval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "journal")
	s, err := drive.Open(filepath.Join(parent, "store"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var mu sync.Mutex
	var sent []byte
	var posts, syncs int
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == "POST" {
			posts++
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			if posts == 1 {
				sent = body
				w.WriteHeader(503)
				return
			}
			if !bytes.Equal(sent, body) {
				t.Error("different replay")
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		if r.URL.Path == "/v1/stable" {
			syncs++
		}
		s.ServeHTTP(w, r)
	}))
	defer api.Close()
	ws, token := strings.Repeat("b", 32), strings.Repeat("a", 64)
	c, err := bridge.New(api.URL, ws, token)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Open(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	if err = c.ApplyStable(ctx, 0, drive.Operation{Kind: "create", Path: "/fixture", Data: []byte("bytes")}); !errors.Is(err, bridge.ErrPending) {
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	state, id, err := bridge.PendingID(root, ws)
	if err != nil || state != "pending" || len(id) != 32 {
		t.Fatal(state, err)
	}
	args := []string{"--server", api.URL, "--workspace", ws, "--journal", root, "--parent-pid", strconv.Itoa(os.Getppid()), "--recover-only"}
	check := func(extra ...string) (string, error) {
		var out bytes.Buffer
		err := run(ctx, append(args, extra...), strings.NewReader(token+"\n"), &out)
		return out.String(), err
	}
	wrong := "0" + id[1:]
	if wrong == id {
		wrong = "1" + id[1:]
	}
	if _, err = check(); !errors.Is(err, bridge.ErrPending) {
		t.Fatal(err)
	}
	if _, err = check("--retry-pending", wrong); !errors.Is(err, bridge.ErrPending) {
		t.Fatal(err)
	}
	if s.Status().Revision != 0 {
		t.Fatal("replayed without confirmation")
	}
	data, err := check("--retry-pending", id)
	var ack struct {
		Stable   bool
		Revision int
	}
	if err != nil || json.Unmarshal([]byte(data), &ack) != nil || !ack.Stable || ack.Revision != 1 {
		t.Fatal(data, err)
	}
	if state, err := bridge.Status(root, ws); err != nil || state != "idle" {
		t.Fatal(state, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if posts != 2 || syncs != 2 {
		t.Fatal(posts, syncs)
	}
}

// A retained conflict must be inspectable after ordinary detach, without
// turning its newer server revision into a receipt for the original write.
func TestInspectConflict(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "journal")
	s, err := drive.Open(filepath.Join(parent, "store"), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	api := httptest.NewServer(s)
	defer api.Close()
	ws, token := strings.Repeat("b", 32), strings.Repeat("a", 64)
	c, err := bridge.New(api.URL, ws, token)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Open(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	op := drive.Operation{Kind: "create", Path: "/fixture", Data: []byte("published")}
	if err = c.Apply(ctx, 0, op); err != nil {
		t.Fatal(err)
	}
	op.Data = []byte("disputed")
	if err = c.ApplyStable(ctx, 0, op); !errors.Is(err, bridge.ErrConflict) {
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	state, id, err := bridge.PendingID(root, ws)
	if err != nil || state != "conflict" || len(id) != 32 {
		t.Fatal(state, err)
	}
	before, err := os.ReadFile(filepath.Join(root, "request"))
	if err != nil {
		t.Fatal(err)
	}
	inspect := func(pin string) (string, error) {
		args := []string{"--server", api.URL, "--workspace", ws, "--journal", root, "--parent-pid", strconv.Itoa(os.Getppid()), "--recover-only", "--inspect-conflict", pin}
		var out bytes.Buffer
		err := run(ctx, args, strings.NewReader(token+"\n"), &out)
		return out.String(), err
	}
	wrong := "0" + id[1:]
	if wrong == id {
		wrong = "1" + id[1:]
	}
	if data, err := inspect(wrong); err == nil || data != "" {
		t.Fatal("incorrect ID accepted")
	}
	data, err := inspect(id)
	var evidence struct {
		Stable   bool
		Revision int
		Retained string
	}
	if err != nil || json.Unmarshal([]byte(data), &evidence) != nil || !evidence.Stable || evidence.Revision != 1 || evidence.Retained != id {
		t.Fatal(data, err)
	}
	after, err := os.ReadFile(filepath.Join(root, "request"))
	if err != nil || !bytes.Equal(before, after) || s.Status().Revision != 1 {
		t.Fatal("inspection changed state", err)
	}
}
