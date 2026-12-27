package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"volumi.local/server/drive"
)

// These tests run the real supervisor and helper processes over loopback TCP
// and never ask the kernel to mount. A file stands for the mount table entry.
func TestMain(m *testing.M) {
	if marker := os.Getenv("VOLUMI_TEST_ATTACHED"); marker != "" {
		attached = func(string) bool { _, err := os.Stat(marker); return err == nil }
		silence, _ = time.ParseDuration(os.Getenv("VOLUMI_TEST_SILENCE"))
		calm, _ = time.ParseDuration(os.Getenv("VOLUMI_TEST_CALM"))
		main()
		return
	}
	os.Exit(m.Run())
}

type rig struct {
	t               *testing.T
	store           *drive.Store
	down, lost      atomic.Bool // lost: another writer owns the drive
	journal, marker string
	calm, silence   string
	export          string
	token           string
	args            []string
	cmd             *exec.Cmd
	in              io.WriteCloser
	out             *bufio.Reader
	stderr          logBuffer
	client          *kernel
	root            string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0700)
	r := &rig{t: t, token: strings.Repeat("ab", 32), calm: "200ms", silence: "1m", journal: filepath.Join(dir, "journal"), marker: filepath.Join(dir, "attached")}
	if r.store, err = drive.CreateJournal(filepath.Join(dir, "store"), 64<<20); err != nil {
		t.Fatal(err)
	}
	var key atomic.Value
	key.Store("")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	api := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		k := q.Header.Get("X-Volumi-Hold")
		switch {
		case r.down.Load():
			w.WriteHeader(503)
		case q.URL.Path == "/v1/hold" && key.CompareAndSwap("", k):
			w.Write([]byte(`{"held":true,"revision":0}`))
		case q.URL.Path == "/v1/release" && k != "" && key.CompareAndSwap(k, ""):
			w.Write([]byte(`{"released":true}`))
		case k != "" && (r.lost.Load() || k != key.Load()):
			w.WriteHeader(409)
		default:
			r.store.ServeHTTP(w, q)
		}
	})}
	go api.Serve(listener)
	r.args = []string{"--local-first", "--control", "--supervise", "--parent-pid", strconv.Itoa(os.Getpid()),
		"--server", "http://" + listener.Addr().String(), "--workspace", strings.Repeat("a", 32), "--journal", r.journal}
	t.Cleanup(func() {
		if pid := 0; t.Failed() && r.cmd != nil && r.cmd.ProcessState == nil {
			if pid = r.worker(); pid != 0 {
				t.Log(r.control("sync-status"))
				syscall.Kill(pid, syscall.SIGQUIT) // where was it stuck
				time.Sleep(200 * time.Millisecond)
			}
		}
		os.Remove(r.marker)
		if r.cmd != nil && r.cmd.ProcessState == nil && r.client != nil && r.export != "" {
			if conn, err := net.Dial("tcp4", fmt.Sprint("127.0.0.1:", r.client.port)); err == nil {
				if r.client.conn != nil {
					r.client.conn.Close()
				}
				r.client.conn = conn
				r.unmount()
			}
		}
		if r.cmd != nil && r.cmd.ProcessState == nil {
			r.cmd.Process.Signal(syscall.SIGTERM)
			r.cmd.Wait()
		}
		api.Close()
		r.store.Close()
		if t.Failed() {
			t.Log(r.store.Status(), r.stderr.String())
		}
	})
	return r
}

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// start launches the supervisor and returns what it announced.
func (r *rig) start(extra ...string) (state startup, err error) {
	r.t.Helper()
	r.cmd = exec.Command(os.Args[0], append(slices.Clone(r.args), extra...)...)
	r.cmd.Env = append(os.Environ(), "VOLUMI_TEST_ATTACHED="+r.marker, "VOLUMI_TEST_CALM="+r.calm, "VOLUMI_TEST_SILENCE="+r.silence)
	r.cmd.Stderr = &r.stderr
	r.cmd.WaitDelay = time.Second
	r.in, _ = r.cmd.StdinPipe()
	out, _ := r.cmd.StdoutPipe()
	r.out = bufio.NewReader(out)
	if err := r.cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	io.WriteString(r.in, r.token+"\n")
	line, err := r.out.ReadBytes('\n')
	if err != nil {
		return state, fmt.Errorf("no start: %w, %v", err, r.cmd.Wait())
	}
	return state, json.Unmarshal(line, &state)
}

// mount starts a fresh helper, mounts as the kernel would and records it.
func (r *rig) mount() {
	r.t.Helper()
	state, err := r.start()
	if err != nil {
		r.t.Fatal(err)
	}
	_, export, _ := strings.Cut(state.Source, ":")
	r.export = export
	r.client = &kernel{t: r.t, port: state.Port, xid: 1}
	reply := r.client.send(100005, 1, opaque(export))
	if len(reply) != 24+4+36+8 || binary.BigEndian.Uint32(reply[24:]) != 0 {
		r.t.Fatalf("mount %x", reply)
	}
	r.root = string(reply[32:64])
	os.WriteFile(r.marker, nil, 0600)
}

// unmount says goodbye as umount does once every write is out.
func (r *rig) unmount() {
	r.t.Helper()
	os.Remove(r.marker)
	r.client.send(100005, 3, opaque(r.export))
	r.client.conn.Close()
}
func (r *rig) control(command string) map[string]any {
	r.t.Helper()
	io.WriteString(r.in, command+"\n")
	line, err := r.out.ReadBytes('\n')
	var out map[string]any
	if err != nil || json.Unmarshal(line, &out) != nil {
		r.t.Fatal("control", command, err, string(line))
	}
	return out
}
func (r *rig) until(what string, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatal("timeout: ", what, " ", r.stderr.String())
		}
	}
}

// worker is the helper process below the supervisor, or 0.
func (r *rig) worker() int {
	out, _ := exec.Command("pgrep", "-P", strconv.Itoa(r.cmd.Process.Pid)).Output()
	pid, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return pid
}
func (r *rig) crash() {
	r.t.Helper()
	pid := 0
	r.until("a helper to kill", func() bool { pid = r.worker(); return pid != 0 })
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		r.t.Fatal(err)
	}
}

// replace returns once the killed helper is gone and another one runs.
func (r *rig) replace() {
	r.t.Helper()
	old := 0
	r.until("a helper to kill", func() bool { old = r.worker(); return old != 0 })
	syscall.Kill(old, syscall.SIGKILL)
	r.until("another helper", func() bool { now := r.worker(); return now != 0 && now != old })
}

// kernel is an NFS client that behaves like a kernel mount: it reconnects,
// retransmits the same call, and repeats calls the server postponed.
type kernel struct {
	t     *testing.T
	port  int
	xid   uint32
	conn  net.Conn
	waits int
	limit time.Duration
	last  []byte
}

func (k *kernel) frame(program, proc uint32, args []byte) []byte {
	k.xid++
	uid := uint32(os.Getuid())
	cred := append(append(words(0), opaque("test")...), words(uid, 20, 0)...)
	call := append(words(k.xid, 0, 2, program, 3, proc, 1, uint32(len(cred))), cred...)
	call = append(append(call, words(0, 0)...), args...)
	return append(words(uint32(len(call))|1<<31), call...)
}
func (k *kernel) send(program, proc uint32, args []byte) []byte {
	k.t.Helper()
	k.last = k.frame(program, proc, args)
	return k.repeat(k.last)
}

// repeat sends the same call again, as after a lost reply.
func (k *kernel) repeat(call []byte) []byte {
	k.t.Helper()
	xid := binary.BigEndian.Uint32(call[4:])
	limit := k.limit
	if limit == 0 {
		limit = 20 * time.Second
	}
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if k.conn == nil {
			conn, err := net.Dial("tcp4", fmt.Sprint("127.0.0.1:", k.port))
			if err != nil {
				k.t.Error("the port was dead while mounted:", err)
				continue
			}
			k.conn = conn
		}
		k.conn.SetDeadline(end)
		if _, err := k.conn.Write(call); err == nil {
			var mark [4]byte
			if _, err = io.ReadFull(k.conn, mark[:]); err == nil {
				reply := make([]byte, binary.BigEndian.Uint32(mark[:])&^(1<<31))
				if _, err = io.ReadFull(k.conn, reply); err == nil && binary.BigEndian.Uint32(reply) == xid {
					return reply
				}
			}
		}
		k.conn.Close()
		k.conn = nil
	}
	k.t.Fatal("no answer to call ", binary.BigEndian.Uint32(call[24:]))
	return nil
}

// call returns the NFS status and the body behind it.
func (k *kernel) call(proc uint32, args ...[]byte) (uint32, []byte) {
	k.t.Helper()
	for end := time.Now().Add(12 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		reply := k.send(100003, proc, bytes.Join(args, nil))
		if len(reply) < 28 {
			k.t.Fatalf("proc %d refused: %x", proc, reply)
		}
		status := binary.BigEndian.Uint32(reply[24:])
		if status != 10008 {
			return status, reply[28:]
		}
		k.waits++
	}
	k.t.Fatal("postponed forever ", proc)
	return 0, nil
}
func (k *kernel) ok(proc uint32, args ...[]byte) []byte {
	k.t.Helper()
	status, body := k.call(proc, args...)
	if status != 0 {
		k.t.Fatal("proc ", proc, " status ", status)
	}
	return body
}
func (k *kernel) mkdir(dir, name string) string {
	k.t.Helper()
	return string(k.ok(9, opaque(dir), opaque(name), words(1, 0755, 0, 0, 0, 0, 0))[8:40])
}
func (k *kernel) create(dir, name string) string {
	k.t.Helper()
	return string(k.ok(8, opaque(dir), opaque(name), words(1, 1, 0644, 0, 0, 0, 0, 0))[8:40])
}
func (k *kernel) rename(from, name, to, next string) {
	k.t.Helper()
	k.ok(14, opaque(from), opaque(name), opaque(to), opaque(next))
}

// write returns the write verifier. Data counts as safe only when a later
// COMMIT reports the same one.
func (k *kernel) write(h string, off int, data []byte, stable uint32) string {
	k.t.Helper()
	body := k.ok(7, opaque(h), words(0, uint32(off), uint32(len(data)), stable), opaque(string(data)))
	return string(body[len(body)-8:])
}
func (k *kernel) commit(h string) string {
	k.t.Helper()
	body := k.ok(21, opaque(h), words(0, 0, 0))
	return string(body[len(body)-8:])
}
func (k *kernel) read(h string, off, count int) []byte {
	k.t.Helper()
	body := k.ok(6, opaque(h), words(0, uint32(off), uint32(count)))
	n := binary.BigEndian.Uint32(body[88:])
	return body[100 : 100+n]
}

// fileID and size of a handle.
func (k *kernel) stat(h string) (uint64, uint64) {
	k.t.Helper()
	body := k.ok(1, opaque(h))
	return binary.BigEndian.Uint64(body[52:]), binary.BigEndian.Uint64(body[20:])
}

// The helper dies at random points, sometimes with the server unreachable.
// Every handle stays valid and every answered byte survives, unstable ones
// too. The client never sends them again, as macOS does not.
func TestSuperviseCrash(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.calm = "0s" // these are not a crash loop
	r.mount()
	k, rng := r.client, rand.New(rand.NewSource(3))
	type file struct {
		h, name string
		id      uint64
		data    []byte
	}
	dirs := map[string]string{"/a": k.mkdir(r.root, "a"), "/b": k.mkdir(r.root, "b")}
	var files []*file
	crashes := 0
	for step := range 240 {
		if len(files) < 12 {
			f := &file{name: fmt.Sprintf("/a/f%d", step)}
			f.h = k.create(dirs["/a"], path.Base(f.name))
			f.id, _ = k.stat(f.h)
			files = append(files, f)
		}
		f := files[rng.Intn(len(files))]
		switch rng.Intn(5) {
		case 0:
			data := make([]byte, 1+rng.Intn(3000))
			rng.Read(data)
			off := rng.Intn(len(f.data) + 1)
			k.write(f.h, off, data, 2)
			f.data = append(f.data[:off:off], append(data, f.data[min(len(f.data), off+len(data)):]...)...)
		case 1: // unstable, then a commit that may meet another helper
			at := len(f.data)
			data := make([]byte, 1+rng.Intn(5000))
			rng.Read(data)
			f.data = append(f.data, data...)
			before := k.write(f.h, at, data, 0)
			if rng.Intn(2) == 0 {
				r.crash()
				crashes++
			}
			if k.commit(f.h) != before { // macOS would not send them again
				t.Fatal("asked for bytes again")
			}
		case 2:
			to := map[string]string{"/a": "/b", "/b": "/a"}[path.Dir(f.name)]
			k.rename(dirs[path.Dir(f.name)], path.Base(f.name), dirs[to], path.Base(f.name))
			f.name = path.Join(to, path.Base(f.name))
		case 3:
			if got := k.read(f.h, 0, 1<<20); !bytes.Equal(got, f.data) {
				t.Fatal(step, "content of ", f.name, len(got), len(f.data))
			}
		case 4:
			if id, size := k.stat(f.h); id != f.id || size != uint64(len(f.data)) {
				t.Fatal(step, "identity of ", f.name, id, f.id, size, len(f.data))
			}
		}
		if step%60 == 59 { // dies while the server is away
			r.down.Store(true)
			before := k.waits
			r.crash()
			crashes++
			back := time.AfterFunc(300*time.Millisecond, func() { r.down.Store(false) })
			k.stat(f.h)
			back.Stop()
			r.down.Store(false)
			if k.waits == before {
				t.Fatal("not asked to retry while the server was away")
			}
		}
	}
	r.until("sync", func() bool { return r.control("sync-status")["state"] == "synced" })
	for _, f := range files {
		if id, _ := k.stat(f.h); id != f.id || !bytes.Equal(k.read(f.h, 0, 1<<20), f.data) {
			t.Fatal("final content of ", f.name)
		}
	}
	if status, _ := k.call(1, opaque(f32(files[0].h))); status != 70 {
		t.Fatal("forged handle ", status)
	}
	// Forget everything at once: what remains is what the server has.
	r.crash()
	for _, f := range files {
		if !bytes.Equal(k.read(f.h, 0, 1<<20), f.data) {
			t.Fatal("server content of ", f.name)
		}
	}
	t.Logf("%d crashes, %d postponed calls", crashes, k.waits)
}
func f32(h string) string { b := []byte(h); b[31] ^= 1; return string(b) }

// An exclusive create whose reply was lost with the helper must succeed again,
// and a removed file must stay stale in every later helper.
func TestSuperviseExclusiveAndStale(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.mount()
	k := r.client
	r.down.Store(true) // so that only the journal knows about the first round
	args := [][]byte{opaque(r.root), opaque("lock"), words(2), []byte("12345678")}
	first := string(k.ok(8, args...)[8:40])
	gone := k.create(r.root, "gone")
	k.ok(12, opaque(r.root), opaque("gone"))
	for _, landed := range []bool{false, true} {
		if landed {
			r.until("sync", func() bool { return r.control("sync-status")["state"] == "synced" })
		}
		r.crash()
		r.down.Store(false)
		if again := string(k.ok(8, args...)[8:40]); again != first {
			t.Fatal("the retry made another file")
		}
		args[3] = []byte("87654321")
		if status, _ := k.call(8, args...); status != 17 {
			t.Fatal("a second creator won ", status)
		}
		args[3] = []byte("12345678")
		if status, _ := k.call(1, opaque(gone)); status != 70 {
			t.Fatal("removed file ", status)
		}
	}
}

// A journal that cannot be opened must not leave a dead port. The mount waits
// and continues once it can, or a person gives up its unwritten pages.
func TestSuperviseHold(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.mount()
	k := r.client
	h := k.create(r.root, "f")
	k.write(h, 0, []byte("kept"), 2)
	queue := filepath.Join(r.journal, "pending-writes")
	block := func() {
		if err := os.Chmod(queue, 0); err != nil {
			t.Fatal(err)
		}
		r.crash()
		r.until("repeated failures", func() bool { return strings.Count(r.stderr.String(), "helper died") >= 2 })
	}
	block()
	reply := k.send(100003, 1, opaque(h))
	if status := binary.BigEndian.Uint32(reply[24:]); status != 10008 {
		t.Fatal("status ", status)
	}
	if s := r.control("sync-status"); s["state"] != "blocked" { // its journal cannot be opened
		t.Fatal(s)
	}
	os.Chmod(queue, 0700)
	if got := k.read(h, 0, 99); string(got) != "kept" {
		t.Fatalf("%q", got)
	}

	k.write(h, 4, []byte(" and typed"), 0) // accepted, and not in the journal yet
	block()
	if s := r.control("abandon"); s["abandoned"] != true {
		t.Fatal(s)
	}
	os.Chmod(queue, 0700)
	r.until("an error instead of a retry", func() bool {
		return binary.BigEndian.Uint32(k.send(100003, 7, slices.Concat(opaque(h), words(0, 0, 4, 0), opaque("lost")))[24:]) == 5
	})
	k.ok(1, opaque(r.root)) // unmount looks at the root
	k.ok(18, opaque(r.root))
	r.unmount()
	r.cmd.Process.Signal(syscall.SIGTERM)
	if err := r.cmd.Wait(); err != nil {
		t.Fatal(err, r.stderr.String())
	}
	// macOS reported success for those bytes, whatever the helper answered. They
	// come back first, before anything else may change the drive.
	if noUnsaved(r.journal) == nil {
		t.Fatal("accepted bytes were dropped")
	}
	command := func(args ...string) (string, error) {
		var out bytes.Buffer
		args = append(append([]string{"--local-first", "--parent-pid", strconv.Itoa(os.Getppid())}, args...), r.args[5:]...)
		err := run(context.Background(), args, strings.NewReader(r.token+"\n"), &out)
		return out.String(), err
	}
	for _, args := range [][]string{{"--recover-only", "--release"}, {"--control"}} {
		if out, err := command(args...); err == nil || !strings.Contains(err.Error(), "--recover-only first") {
			t.Fatal(args, out, err)
		}
	}
	if _, err := r.start(); err == nil {
		t.Fatal("mounted over unsaved files")
	}
	if out, err := command("--recover-only"); err != nil || !strings.Contains(out, `"synced"`) || noUnsaved(r.journal) != nil {
		t.Fatal(out, err)
	}
	if left, _ := filepath.Glob(filepath.Join(r.journal, "unsaved-*")); len(left) != 0 {
		t.Fatal(left)
	}
	// The journal is intact and a new mount serves it.
	r.mount()
	body := r.client.ok(3, opaque(r.root), opaque("f"))
	if got := r.client.read(string(body[4:36]), 0, 99); string(got) != "kept and typed" {
		t.Fatalf("%q", got)
	}
	if status, _ := r.client.call(1, opaque(h)); status != 70 {
		t.Fatal("handle of an earlier mount ", status)
	}
}

// Waiting cannot return a drive that the server gave to someone else.
func TestSuperviseReportsStuck(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.mount()
	h := r.client.create(r.root, "f")
	r.client.write(h, 0, []byte("kept"), 2)
	r.lost.Store(true)
	r.crash()
	r.until("a stop that a person can see", func() bool { return r.control("sync-status")["state"] == "blocked" })
	r.lost.Store(false)
	r.until("recovery", func() bool { return r.control("sync-status")["state"] == "synced" })
	if got := r.client.read(h, 0, 99); string(got) != "kept" {
		t.Fatalf("%q", got)
	}
}

// Neither a signal nor the death of the supervisor or its parent ends a
// helper while the mount exists, and a mount without any helper can continue.
// The app returns the drive before it gives up the only token that can.
func TestReleaseCommand(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.mount()
	r.client.write(r.client.create(r.root, "f"), 0, []byte("synced"), 2)
	r.until("sync", func() bool { return r.control("sync-status")["state"] == "synced" })
	release := func() (string, error) {
		var out bytes.Buffer
		args := []string{"--local-first", "--recover-only", "--release", "--parent-pid", strconv.Itoa(os.Getppid())}
		err := run(context.Background(), append(args, r.args[5:]...), strings.NewReader(r.token+"\n"), &out)
		return out.String(), err
	}
	if out, err := release(); err == nil {
		t.Fatal("released a mounted drive", out)
	}
	r.unmount()
	r.cmd.Process.Signal(syscall.SIGTERM)
	if err := r.cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if out, err := release(); err != nil || out != "{\"released\":true}\n" {
		t.Fatal(out, err)
	}
}

func TestSuperviseDeferredExit(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.mount()
	k := r.client
	h := k.create(r.root, "f")
	r.cmd.Process.Signal(syscall.SIGTERM)
	r.until("deferral", func() bool { return strings.Contains(r.stderr.String(), "exit deferred") })
	k.write(h, 0, []byte("after SIGTERM"), 2)
	r.crash() // still replaced while waiting
	k.write(h, 0, []byte("after a crash"), 2)

	worker := 0
	r.until("helper", func() bool { worker = r.worker(); return worker != 0 })
	r.cmd.Process.Kill()
	r.cmd.Wait()
	k.write(h, 0, []byte("no supervisor"), 2)
	if _, err := r.start("--resume-mount"); err == nil {
		t.Fatal("a second helper took a live mount")
	}
	if _, err := r.start(); err == nil {
		t.Fatal("a new mount replaced an attached one")
	}
	syscall.Kill(worker, syscall.SIGKILL)
	k.conn.Close()
	k.conn = nil
	var state startup
	r.until("resume", func() (ok bool) {
		var err error
		state, err = r.start("--resume-mount")
		return err == nil
	})
	if state.Port != k.port {
		t.Fatal("another port")
	}
	if got := k.read(h, 0, 99); string(got) != "no supervisor" {
		t.Fatalf("%q", got)
	}

	// The unmount begins: gone from the table, but still writing. That is the
	// moment a helper once left, and the unmount then never finished.
	os.Remove(r.marker)
	r.cmd.Process.Signal(syscall.SIGTERM)
	for i := range 5 {
		time.Sleep(150 * time.Millisecond)
		if i == 2 {
			r.crash()
		}
		k.write(h, 0, []byte(fmt.Sprint("flushed late ", i)), 2)
	}
	if got := k.read(h, 0, 99); string(got) != "flushed late 4" {
		t.Fatalf("%q", got)
	}
	r.unmount()
	if err := r.cmd.Wait(); err != nil {
		t.Fatal(err, r.stderr.String())
	}
	if _, err := r.start("--resume-mount"); err == nil {
		t.Fatal("resumed a mount that is gone")
	}
}

// A forced unmount says no goodbye. The helper leaves after a long silence,
// and the journal can be mounted again.
func TestSuperviseSilentUnmount(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.silence = "600ms"
	r.mount()
	os.Remove(r.marker)
	r.client.conn.Close()
	begin := time.Now()
	r.cmd.Process.Signal(syscall.SIGTERM)
	if err := r.cmd.Wait(); err != nil || time.Since(begin) < 500*time.Millisecond {
		t.Fatal(err, time.Since(begin), r.stderr.String())
	}
	r.mount()
	r.unmount()
}

// The same holds while no helper can open the journal and every pause between
// two tries is shorter than that silence.
func TestSuperviseSilentUnmountWithoutHelper(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.silence, r.calm = "4s", "1m"
	r.mount()
	queue := filepath.Join(r.journal, "pending-writes")
	os.Chmod(queue, 0)
	defer os.Chmod(queue, 0700)
	os.Remove(r.marker)
	r.client.conn.Close()
	r.crash()
	r.cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- r.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err, r.stderr.String())
		}
	// Pauses of 0.1, 0.2, 0.4, 0.8, 1.6 and 3.2 s end first. The next is
	// longer than the silence.
	case <-time.After(6 * time.Second):
		t.Fatal("still held ", r.stderr.String())
	}
}

// A person may give up between two helpers. The next one must know.
func TestSuperviseAbandonDuringPause(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.calm = "1m"
	r.mount()
	k := r.client
	h := k.create(r.root, "f")
	queue := filepath.Join(r.journal, "pending-writes")
	os.Chmod(queue, 0)
	r.crash()
	// Three failures lead to a pause of 0.4 s or more.
	r.until("a pause", func() bool { return strings.Count(r.stderr.String(), "helper died") >= 4 && r.worker() == 0 })
	r.control("abandon")
	r.down.Store(true) // a helper could now start, but only wait
	os.Chmod(queue, 0700)
	time.Sleep(1500 * time.Millisecond) // past the end of that pause
	if status := binary.BigEndian.Uint32(k.send(100003, 1, opaque(h))[24:]); status != 5 {
		t.Fatal("status ", status)
	}
	r.down.Store(false)
	r.unmount()
}

// The kernel's table is readable without asking any file system.
func TestMountSources(t *testing.T) {
	list, err := mountSources()
	if err != nil || len(list) == 0 || !attached(list[0]) || attached("127.0.0.1:/none") {
		t.Fatal(list, err)
	}
}

// The normal mode has no supervisor, but the app can still die or be forced to
// quit under a mounted volume. The helper keeps answering until the unmount.
func TestPlainDeferredExit(t *testing.T) {
	t.Parallel()
	for _, mode := range [][]string{{"--control"}, {"--control", "--local-first"}} {
		r := newRig(t)
		r.args = append(mode, r.args[3:]...)
		r.mount()
		h := r.client.create(r.root, "f")
		r.cmd.Process.Signal(syscall.SIGTERM)
		r.until("deferral", func() bool { return strings.Contains(r.stderr.String(), "exit deferred") })
		r.in.Close() // the app is gone, and so is its pipe
		r.client.write(h, 0, []byte("after the app"), 2)
		if got := r.client.read(h, 0, 99); string(got) != "after the app" {
			t.Fatalf("%q", got)
		}
		r.unmount()
		if err := r.cmd.Wait(); err != nil {
			t.Fatal(err, r.stderr.String())
		}
		// Without a mount nothing is deferred.
		if _, err := r.start(); err != nil {
			t.Fatal(err)
		}
		begin := time.Now()
		r.cmd.Process.Signal(syscall.SIGTERM)
		if err := r.cmd.Wait(); err != nil || time.Since(begin) > 5*time.Second {
			t.Fatal(err, time.Since(begin), r.stderr.String())
		}
	}
}
