package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"volumi.local/server/bridge"
)

func TestBoundaries(t *testing.T) {
	if !endpointOK("http://127.0.0.1:1") {
		t.Fatal("valid loopback rejected")
	}
	for _, s := range []string{"http://localhost:80", "http://127.0.0.2:1", "http://127.0.0.1:0", "http://0.0.0.0:8080", "http://127.0.0.1:100/path", "https://10.0.0.1:80", "127.0.0.1:9999", "http://user@127.0.0.1:1"} {
		if endpointOK(s) {
			t.Fatal("accepted unsafe endpoint")
		}
	}
	if err := run(context.Background(), []string{"--parent-pid", "1", "--workspace", strings.Repeat("a", 32), "--server", "http://127.0.0.1:1", "--journal", "/unused"}, strings.NewReader(""), io.Discard); err == nil {
		t.Fatal("invalid parent")
	}
	for _, s := range []string{"", strings.Repeat("0", 65), strings.Repeat("x", 64)} {
		if _, err := readToken(context.Background(), strings.NewReader(s)); err == nil {
			t.Fatal("invalid token accepted")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchParent(ctx, 1, cancel)
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("parent mismatch ignored")
	}
}

func words(values ...uint32) []byte {
	var b []byte
	for _, v := range values {
		b = binary.BigEndian.AppendUint32(b, v)
	}
	return b
}
func opaque(s string) []byte {
	b := append(words(uint32(len(s))), s...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

// Opt-in. Both binaries must have been built into a fresh directory under
// .local-build. No mount helper, external network or OS registration is used.
func TestLoopbackBinaries(t *testing.T) { loopbackBinaries(t, false) }
func TestQueuedBinaries(t *testing.T)   { loopbackBinaries(t, true) }
func loopbackBinaries(t *testing.T, queued bool) {
	dir := os.Getenv("VOLUMI_NFS_BIN")
	if dir == "" {
		t.Skip("set VOLUMI_NFS_BIN to an isolated local build directory")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	base, err := filepath.Abs("../../../.local-build")
	must(err)
	real, err := filepath.EvalSymlinks(dir)
	must(err)
	bundle := filepath.Dir(filepath.Dir(dir))
	staged := filepath.Dir(bundle) == base && strings.HasPrefix(filepath.Base(bundle), "Volumi-Development-") && dir == filepath.Join(bundle, "Contents", "Helpers")
	if real != dir || (filepath.Dir(dir) != base && !staged) {
		t.Fatal("unexpected fixture location")
	}
	fixture, err := os.MkdirTemp(base, "rpc-")
	must(err)
	t.Log("retained fixture", fixture)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	srv := func(args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, filepath.Join(dir, "volumi-server"), append(args, "--data-dir", filepath.Join(fixture, "volume"))...)
	}
	must(srv("init").Run())
	pair, err := srv("pair", "create").Output()
	must(err)
	var code struct{ Code string }
	must(json.Unmarshal(pair, &code))
	pid := strconv.Itoa(os.Getpid())
	launch := func(cmd *exec.Cmd, state any) func() {
		t.Helper()
		stdout, err := cmd.StdoutPipe()
		must(err)
		cmd.Stderr = os.Stderr
		must(cmd.Start())
		stopped := false
		stop := func() {
			if !stopped {
				stopped = true
				if err := cmd.Process.Signal(os.Interrupt); err != nil {
					t.Error(err)
				}
				if err := cmd.Wait(); err != nil {
					t.Error(err)
				}
			}
		}
		t.Cleanup(stop)
		must(json.NewDecoder(io.LimitReader(stdout, 4096)).Decode(state))
		return stop
	}
	var state struct{ Endpoint, Workspace string }
	stopServer := launch(srv("serve", "--listen", "127.0.0.1:0", "--parent-pid", pid), &state)
	defer stopServer()
	if !endpointOK(state.Endpoint) {
		t.Fatal("nonloopback server")
	}
	client := http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Post(state.Endpoint+"/v1/pair", "application/json", strings.NewReader(`{"code":"`+code.Code+`"}`))
	must(err)
	var auth struct{ Token, Workspace string }
	defer resp.Body.Close()
	must(json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&auth))
	if resp.StatusCode != 200 || auth.Workspace != state.Workspace {
		t.Fatal("pairing")
	}
	sample := "hello\x00native"
	for _, readOnly := range []bool{false, true} {
		cmd := exec.CommandContext(ctx, filepath.Join(dir, "volumi-nfs"), "--server", state.Endpoint, "--workspace", auth.Workspace, "--parent-pid", pid, "--journal", filepath.Join(fixture, "journal"))
		if queued {
			cmd.Args = append(cmd.Args, "--test-hold", "--test-queue")
		} else if readOnly {
			cmd.Args = append(cmd.Args, "--read-only")
		}
		cmd.Stdin = strings.NewReader(auth.Token + "\n")
		var helper startup
		stopNFS := launch(cmd, &helper)
		defer stopNFS()
		export := strings.TrimPrefix(helper.Source, "127.0.0.1:")
		if !strings.HasPrefix(helper.Source, "127.0.0.1:/") || !validID(export[1:], 64) || helper.Port < 1 || helper.Port > 65535 {
			t.Fatal("unsafe announcement")
		}
		conn, err := net.DialTimeout("tcp4", "127.0.0.1:"+strconv.Itoa(helper.Port), 3*time.Second)
		must(err)
		defer conn.Close()
		must(conn.SetDeadline(time.Now().Add(25 * time.Second)))
		u := binary.BigEndian.Uint32
		request := func(id, prog, proc uint32, parts ...[]byte) []byte {
			t.Helper()
			frame := words(id, 0, 2, prog, 3, proc, 1, 20, 0, 0, uint32(os.Getuid()), uint32(os.Getgid()), 0, 0, 0)
			for _, p := range parts {
				frame = append(frame, p...)
			}
			_, err = conn.Write(append(words(1<<31|uint32(len(frame))), frame...))
			must(err)
			var mark [4]byte
			_, err = io.ReadFull(conn, mark[:])
			must(err)
			n := u(mark[:]) ^ uint32(1<<31)
			if n < 24 || n > 65536 {
				t.Fatal("reply framing")
			}
			data := make([]byte, n)
			_, err = io.ReadFull(conn, data)
			must(err)
			if !bytes.Equal(data[:24], words(id, 1, 0, 0, 0, 0)) {
				t.Fatalf("RPC %d failed", id)
			}
			return data[24:]
		}
		if !bytes.Equal(request(1, 100005, 1, opaque("/wrong")), words(13)) {
			t.Fatal("incorrect capability accepted")
		}
		mount := request(2, 100005, 1, opaque(export))
		if len(mount) != 48 || u(mount) != 0 || u(mount[4:]) != 32 || !bytes.Equal(mount[40:], words(1, 1)) {
			t.Fatal("MNT")
		}
		root := mount[4:40]
		if queued && readOnly {
			lookup := request(3, 100003, 3, root, opaque("fixture"))
			if len(lookup) < 40 || !bytes.Equal(lookup[:8], words(0, 32)) {
				t.Fatal("restart lookup")
			}
			read := request(4, 100003, 6, lookup[4:40], words(0, 0, 128))
			if len(read) < 92 || u(read) != 0 || !bytes.Equal(read[92:], append(words(uint32(len(sample)), 1), opaque(sample)...)) {
				t.Fatal("restart bytes")
			}
		} else if readOnly {
			denied := request(3, 100003, 8, root, opaque("forbidden"), words(1, 1, 0600, 0, 0, 0, 0, 0))
			if !bytes.Equal(denied, words(30, 0, 0)) {
				t.Fatal("expected ROFS on CREATE")
			}
			lookup := request(4, 100003, 3, root, opaque("fixture"))
			if len(lookup) < 40 || !bytes.Equal(lookup[:8], words(0, 32)) {
				t.Fatal("read-only lookup")
			}
			handle := lookup[4:40]
			denied = request(5, 100003, 7, handle, words(0, 0, 1, 2), opaque("x"))
			if !bytes.Equal(denied, words(30, 0, 0)) {
				t.Fatal("expected ROFS on WRITE")
			}
			read := request(6, 100003, 6, handle, words(0, 0, 128))
			if len(read) < 92 || u(read) != 0 || !bytes.Equal(read[92:], append(words(uint32(len(sample)), 1), opaque(sample)...)) {
				t.Fatal("read-only bytes or EOF")
			}
		} else {
			create := request(3, 100003, 8, root, opaque("fixture"), words(1, 1, 0600, 0, 0, 0, 0, 0))
			if len(create) < 44 || !bytes.Equal(create[:12], words(0, 1, 32)) {
				t.Fatal("CREATE")
			}
			handle := create[8:44]
			if queued {
				staged := request(8, 100003, 7, handle, words(0, 0, uint32(len(sample)), 0), opaque("early\x00native"))
				if len(staged) < 28 || u(staged) != 0 || !bytes.Equal(staged[len(staged)-16:len(staged)-8], words(uint32(len(sample)), 0)) {
					t.Fatalf("unstable %x", staged)
				}
				barrier := request(9, 100003, 21, handle, words(0, 0, 0))
				if len(barrier) < 20 || u(barrier) != 0 || !bytes.Equal(barrier[len(barrier)-8:], staged[len(staged)-8:]) {
					t.Fatalf("COMMIT %x", barrier)
				}
				early, err := bridge.New(state.Endpoint, auth.Workspace, auth.Token)
				must(err)
				e, err := early.Stat(ctx, "/fixture")
				must(err)
				b, err := early.Read(ctx, e, 0, len(sample))
				must(err)
				if string(b) != "early\x00native" {
					t.Fatal("COMMIT missing bytes")
				}
				early.Close()
				info, err := os.Stat(filepath.Join(fixture, "journal", "pending-writes", "data"))
				must(err)
				if info.Size() == 0 {
					t.Fatal("FIFO bypassed")
				}
			}
			write := func() []byte {
				return request(4, 100003, 7, handle, words(0, 0, uint32(len(sample)), 2), opaque(sample))
			}
			ack := write()
			if len(ack) < 28 || u(ack) != 0 || !bytes.Equal(ack[len(ack)-16:len(ack)-8], words(uint32(len(sample)), 2)) || !bytes.Equal(ack, write()) {
				t.Fatal("FILE_SYNC or duplicate")
			}
			commit := request(5, 100003, 21, handle, words(0, 0, 0))
			if len(commit) < 20 || u(commit) != 0 || !bytes.Equal(commit[len(commit)-8:], ack[len(ack)-8:]) {
				t.Fatal("COMMIT verifier")
			}
			read := request(6, 100003, 6, handle, words(0, 0, 128))
			if len(read) < 92 || u(read) != 0 || !bytes.Equal(read[92:], append(words(uint32(len(sample)), 1), opaque(sample)...)) {
				t.Fatal("READ or EOF")
			}
		}
		if len(request(7, 100005, 3, opaque(export))) != 0 {
			t.Fatal("UMNT")
		}
		stopNFS()
	}
	c, err := bridge.New(state.Endpoint, auth.Workspace, auth.Token)
	must(err)
	defer c.Close()
	revision, err := c.Revision(ctx)
	must(err)
	file, err := c.Stat(ctx, "/fixture")
	must(err)
	content, err := c.Read(ctx, file, 0, len(sample))
	must(err)
	want := uint64(2)
	if queued {
		want = 3
	}
	if revision != want || file.Size != int64(len(sample)) || string(content) != sample {
		t.Fatal("server receipt/bytes mismatch")
	}
	stopServer()
	must(srv("doctor").Run())
	if queued {
		t.Log("queue staged UNSTABLE, COMMIT readback, FILE_SYNC duplicate, restart and doctor revision 3")
		return
	}
	t.Logf("MNT CREATE FILE_SYNC replay COMMIT READ EOF UMNT read-only CREATE/WRITE denied direct bytes=%d revision=%d doctor", len(sample), revision)
}

func TestCacheControl(t *testing.T) {
	c := &bridge.Client{}
	for _, ro := range []bool{true, false} {
		var out bytes.Buffer
		serveControl(context.Background(), strings.NewReader("cache-stats\ncache-stats\nunknown\ncache-stats\n"), &out, c, ro)
		if got := out.String(); got != strings.Repeat("{\"used\":0,\"limit\":16777216}\n", 2) {
			t.Fatalf("unexpected response %q", got)
		}
	}
	// The app decodes exactly these names, see DriveCache in Helpers.swift.
	var stats bytes.Buffer
	serveControl(context.Background(), strings.NewReader("drive-stats\n"), &stats, c, true)
	if got := stats.String(); got != `{"used":0,"limit":16777216,"trim":12582912,"hits":0,"evictions":0,"state":"unknown","requestBytes":0}`+"\n" {
		t.Fatalf("drive-stats %q", got)
	}
	var out bytes.Buffer
	serveControl(context.Background(), strings.NewReader("retry-pending "+strings.Repeat("a", 32)+"\ncache-stats\n"), &out, c, true)
	if out.Len() != 0 {
		t.Fatal("read-only retry accepted")
	}
}

func TestVolumeNameRequiresPrivateMount(t *testing.T) {
	for _, tc := range []struct {
		ep   string
		args []string
	}{
		{"http://127.0.0.1:9443", []string{"--volume-name", "Desk"}},
		{"https://100.64.0.1:47831", []string{"--test-tailnet-tls", "--volume-name", "../Desk"}},
		{"https://100.64.0.1:47831", []string{"--test-tailnet-tls", "--recover-only", "--volume-name", "Desk"}},
	} {
		args := []string{"--parent-pid", strconv.Itoa(os.Getppid()), "--workspace", strings.Repeat("a", 32), "--journal", "/unused", "--server", tc.ep}
		if err := run(context.Background(), append(args, tc.args...), strings.NewReader(""), io.Discard); err == nil || err.Error() != "invalid private mount name" {
			t.Fatalf("unexpected flag validation %v", err)
		}
	}
}
