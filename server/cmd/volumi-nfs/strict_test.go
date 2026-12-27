package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"volumi.local/server/bridge"
)

// The default mode, with the real server and helper programs and no mount.
// Each is killed while a write is on its way. Whatever was acknowledged must
// be on the server, and an unanswered write must be there whole or not at all.
func TestStrictCrash(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "volumi-server")
	if out, err := exec.Command("go", "build", "-o", bin, "../volumi-server").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	for _, format := range [][]string{nil, {"--test-journal"}} {
		t.Run(fmt.Sprint(format), func(t *testing.T) { t.Parallel(); strictCrash(t, bin, format) })
	}
}

func strictCrash(t *testing.T, bin string, format []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(err)
	must(os.Chmod(dir, 0700))
	data, pid := []string{"--data-dir", filepath.Join(dir, "volume")}, strconv.Itoa(os.Getpid())
	server := func(args ...string) *exec.Cmd { return exec.CommandContext(ctx, bin, append(args, data...)...) }
	must(server(append([]string{"init"}, format...)...).Run())
	var live struct{ Endpoint, Workspace string }
	var serving *exec.Cmd
	serve := func(address string) {
		t.Helper()
		serving = server("serve", "--listen", address, "--parent-pid", pid)
		out, err := serving.StdoutPipe()
		must(err)
		must(serving.Start())
		must(json.NewDecoder(out).Decode(&live))
	}
	serve("127.0.0.1:0")
	defer func() { serving.Process.Kill(); serving.Wait() }()
	raw, err := server("pair", "create").Output()
	must(err)
	var code struct{ Code string }
	must(json.Unmarshal(raw, &code))
	resp, err := http.Post(live.Endpoint+"/v1/pair", "application/json", strings.NewReader(`{"code":"`+code.Code+`"}`))
	must(err)
	var auth struct{ Token, Workspace string }
	must(json.NewDecoder(resp.Body).Decode(&auth))
	resp.Body.Close()

	r := &rig{t: t, token: auth.Token, silence: "1m", calm: "1m", journal: filepath.Join(dir, "journal"), marker: filepath.Join(dir, "attached")}
	r.args = []string{"--control", "--server", live.Endpoint, "--workspace", auth.Workspace, "--parent-pid", pid, "--journal", r.journal}
	defer func() {
		os.Remove(r.marker)
		if r.cmd != nil && r.cmd.ProcessState == nil {
			r.cmd.Process.Kill()
			r.cmd.Wait()
		}
		if t.Failed() {
			t.Log(r.stderr.String())
		}
	}()
	reader, err := bridge.New(live.Endpoint, auth.Workspace, auth.Token)
	must(err)
	defer reader.Close()
	content := func() []byte {
		t.Helper()
		e, err := reader.Stat(ctx, "/f")
		must(err)
		if e.Size == 0 {
			return nil
		}
		b, err := reader.Read(ctx, e, 0, int(e.Size))
		must(err)
		return b
	}
	pending := func() string {
		t.Helper()
		state, id, err := bridge.PendingID(r.journal, auth.Workspace)
		if err != nil || state == "conflict" {
			t.Fatal(state, err)
		}
		return id
	}

	r.mount()
	h := r.client.create(r.root, "f")
	var acked []byte
	replayed := 0
	const rounds = 12
	for round := range rounds {
		victim := r.cmd
		if round%2 == 1 {
			victim = serving
		}
		// Write until one gets no answer or an error.
		stop := make(chan struct{})
		time.AfterFunc(time.Duration(60+round*17)*time.Millisecond, func() { victim.Process.Signal(syscall.SIGKILL); close(stop) })
		var open []byte
		for n := 0; open == nil; n++ {
			next := bytes.Repeat([]byte{byte(round*31 + n + 1)}, 900)
			stable := uint32(n % 2 * 2) // unstable and a commit, or synced at once
			steps := [][]byte{r.client.frame(100003, 7, bytes.Join([][]byte{opaque(h), words(0, uint32(len(acked)), uint32(len(next)), stable), opaque(string(next))}, nil))}
			if stable == 0 {
				steps = append(steps, r.client.frame(100003, 21, append(opaque(h), words(0, 0, 0)...)))
			}
			for _, call := range steps {
				if status := r.client.once(call); status != 0 {
					open = next
				}
			}
			if open == nil {
				acked = append(acked, next...)
			}
		}
		<-stop
		victim.Wait()
		id := pending()
		if victim == serving {
			serve(strings.TrimPrefix(live.Endpoint, "http://"))
			if id != "" { // as the app does once a person confirmed it
				replayed++
				io.WriteString(r.in, "retry-pending "+id+"\n")
				r.until("the confirmed replay", func() bool { return pending() == "" })
			}
		} else {
			r.client.conn.Close()
			os.Remove(r.marker)
			recover := func(extra ...string) error {
				args := append([]string{"--recover-only"}, r.args[1:]...)
				cmd := exec.CommandContext(ctx, os.Args[0], append(args, extra...)...)
				cmd.Env = append(os.Environ(), "VOLUMI_TEST_ATTACHED="+r.marker)
				cmd.Stdin = strings.NewReader(auth.Token + "\n")
				return cmd.Run()
			}
			err := recover() // finds a receipt if there is one, and never sends
			if id = pending(); (err != nil) != (id != "") {
				t.Fatal("recovery without confirmation: ", err, id)
			}
			if id != "" {
				replayed++
				must(recover("--retry-pending", id))
			}
		}
		got, whole := content(), append(bytes.Clone(acked), open...)
		if !bytes.Equal(got, acked) && !bytes.Equal(got, whole) {
			t.Fatalf("round %d: %d bytes on the server, %d acknowledged, %d open", round, len(got), len(acked), len(open))
		}
		acked = got
		if victim != serving && r.cmd == victim {
			r.mount()
			h = string(r.client.ok(3, opaque(r.root), opaque("f"))[4:36])
		}
		if seen := r.client.read(h, 0, 1<<20); !bytes.Equal(seen, acked) {
			t.Fatalf("round %d: the mount shows %d bytes of %d", round, len(seen), len(acked))
		}
	}
	r.unmount()
	r.cmd.Process.Signal(syscall.SIGTERM)
	must(r.cmd.Wait())
	serving.Process.Signal(syscall.SIGTERM)
	serving.Wait()
	must(server("doctor").Run())
	t.Logf("%d kills, %d confirmed replays, %d bytes", rounds, replayed, len(acked))
}

// once sends a call one time and returns its status, or a number no server
// sends when there was no answer.
func (k *kernel) once(call []byte) uint32 {
	const silent = 1 << 31
	k.conn.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := k.conn.Write(call); err != nil {
		return silent
	}
	var mark [4]byte
	if _, err := io.ReadFull(k.conn, mark[:]); err != nil {
		return silent
	}
	reply := make([]byte, binary.BigEndian.Uint32(mark[:])&^(1<<31))
	if _, err := io.ReadFull(k.conn, reply); err != nil || len(reply) < 28 {
		return silent
	}
	return binary.BigEndian.Uint32(reply[24:])
}
