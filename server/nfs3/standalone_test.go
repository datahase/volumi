package nfs3

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"volumi.local/server/bridge"
)

// Optional local integration. Run with VOLUMI_TEST_BUNDLED=1 after building
// the Mac development bundle. No RPC socket or OS mount is created.
func TestBundledStorage(t *testing.T) {
	if os.Getenv("VOLUMI_TEST_BUNDLED") != "1" {
		t.Skip("explicit synthetic bundled server check only")
	}
	root, err := filepath.Abs("../../.local-build")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(err)
	real, err := filepath.EvalSymlinks(root)
	must(err)
	if real != root {
		t.Fatal("noncanonical output")
	}
	fixture, err := os.MkdirTemp(root, "nfs-drive-")
	must(err)
	t.Log("retaining", fixture)
	binary := filepath.Join(root, "Volumi.app/Contents/Helpers/volumi-server")
	if helpers := os.Getenv("VOLUMI_NFS_BIN"); helpers != "" {
		if !filepath.IsAbs(helpers) {
			t.Fatal("absolute helper path required")
		}
		binary = filepath.Join(helpers, "volumi-server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	command := func(args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, binary, append(args, "--data-dir", filepath.Join(fixture, "volume"))...)
	}
	must(command("init").Run())
	raw, err := command("pair", "create").Output()
	must(err)
	var code struct{ Code string }
	must(json.Unmarshal(raw, &code))
	var identity struct{ Token, Workspace string }
	var endpoint string
	for round := 0; round < 2; round++ {
		func() {
			address := "127.0.0.1:0"
			if endpoint != "" {
				u, err := url.Parse(endpoint)
				must(err)
				address = u.Host
			}
			cmd := command("serve", "--listen", address, "--parent-pid", strconv.Itoa(os.Getpid()))
			out, err := cmd.StdoutPipe()
			must(err)
			log, err := os.OpenFile(filepath.Join(fixture, "events.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
			must(err)
			defer log.Close()
			cmd.Stderr = log
			must(cmd.Start())
			defer func() {
				if round == 0 && !t.Failed() {
					must(cmd.Process.Kill())
					if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != -1 {
						t.Fatal("expected signal", err)
					}
					return
				}
				if err := cmd.Process.Signal(os.Interrupt); err != nil {
					t.Error(err)
				}
				if err := cmd.Wait(); err != nil {
					t.Error(err)
				}
			}()
			var state struct{ Endpoint, Workspace string }
			must(json.NewDecoder(io.LimitReader(out, 4096)).Decode(&state))
			u, err := url.Parse(state.Endpoint)
			must(err)
			a, err := netip.ParseAddrPort(u.Host)
			must(err)
			if a.Addr().String() != "127.0.0.1" || u.Scheme != "http" || u.User != nil || state.Endpoint != "http://"+u.Host {
				t.Fatal("unsafe address")
			}
			if round == 0 {
				endpoint = state.Endpoint
				body, err := json.Marshal(map[string]string{"code": code.Code})
				must(err)
				req, err := http.NewRequestWithContext(ctx, "POST", endpoint+"/v1/pair", bytes.NewReader(body))
				must(err)
				req.Header.Set("Content-Type", "application/json")
				h := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
				resp, err := h.Do(req)
				must(err)
				defer resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Fatal("pair status", resp.StatusCode)
				}
				must(json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&identity))
			}
			if state.Endpoint != endpoint || state.Workspace != identity.Workspace {
				t.Fatal("workspace changed")
			}
			c, err := bridge.New(endpoint, identity.Workspace, identity.Token)
			must(err)
			must(c.Open(ctx, filepath.Join(fixture, "journal"), false))
			defer c.Close()
			b, dir, err := NewDriveBackend(ctx, c)
			must(err)
			run := func(req Request) Result {
				t.Helper()
				o, status := b.Do(ctx, req)
				if status != 0 {
					t.Fatalf("procedure %d status %d", req.Proc, status)
				}
				return o
			}
			script := []byte("#!/bin/sh\nprintf 'offline'\\n\n")
			if round == 0 {
				mode := uint32(0600)
				f := run(Request{Proc: 8, Handle: dir, Name: "test.sh", Mode: &mode, Exclusive: []byte("abcdefgh")})
				if !run(Request{Proc: 7, Handle: f.Handle, Data: script, Stability: 2, Count: uint32(len(script))}).Synced {
					t.Fatal("stable write")
				}
				mode = 0700
				run(Request{Proc: 2, Handle: f.Handle, Mode: &mode})
				run(Request{Proc: 15, Handle: f.Handle, Other: dir, Name: "alias"})
				run(Request{Proc: 10, Handle: dir, Name: "soft", Target: "alias"})
			}
			src := run(Request{Proc: 3, Handle: dir, Name: "test.sh"})
			if !run(Request{Proc: 21, Handle: src.Handle}).Synced {
				t.Fatal("commit")
			}
			replay := run(Request{Proc: 8, Handle: dir, Name: "test.sh", Exclusive: []byte("abcdefgh")})
			if !bytes.Equal(replay.Handle, src.Handle) {
				t.Fatal("lost verifier")
			}
			alias := run(Request{Proc: 3, Handle: dir, Name: "alias"})
			soft := run(Request{Proc: 3, Handle: dir, Name: "soft"})
			data := run(Request{Proc: 6, Handle: alias.Handle, Count: 4096})
			target := run(Request{Proc: 5, Handle: soft.Handle})
			if !bytes.Equal(src.Handle, alias.Handle) || alias.Entry.Links != 2 || src.Entry.Mode != 0700 || !bytes.Equal(data.Data, script) || !data.EOF || string(target.Data) != "alias" {
				t.Fatal("restored metadata or bytes")
			}
			rev, err := c.Revision(ctx)
			must(err)
			if rev != 5 {
				t.Fatal("revision", rev)
			}
			t.Logf("round=%d revision=%d hardlink inode=%d links=2 mode=0700 symlink=alias bytes=%d eof=true", round, rev, src.Entry.Inode, len(data.Data))
		}()
	}
	must(command("doctor").Run())
}
