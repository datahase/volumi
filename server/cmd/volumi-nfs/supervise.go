package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/nfs3"
	"volumi.local/server/writequeue"
)

// A kernel client with unwritten pages waits for its server and cannot be
// unmounted without it. A mount must therefore never lose its port, and a new
// helper must accept the handles of the old one:
//
//   - The supervisor owns the listening socket and does nothing else, so a
//     helper crash leaves connections waiting instead of refused.
//   - The mount identity (export, handle key, port) is on disk, next to the
//     journal that makes file identities repeatable.
//   - While no helper can open the journal, the supervisor itself answers
//     "retry later".
//   - Every reply is on disk before its change is durable, so that a call
//     repeated after a crash gets its first answer and is not run again.
//   - Every accepted write is on disk before its reply, because the macOS
//     client does not resend it to a new helper.
//   - Nothing stops while the kernel may still need an answer, see detached.

// identity is a secret: with it, a local process of this user could answer or
// read the mount. It lives in the private journal directory.
type identity struct {
	Export string `json:"export"`
	Key    string `json:"key"`
	Port   int    `json:"port"`
	Boot   string `json:"boot"` // no mount survives a restart of the machine
	// Replies is false in mounts from helpers that kept none on disk.
	Replies bool `json:"replies,omitempty"`
	// Writes is the same for accepted writes, see nfs3.WriteLog.
	Writes bool `json:"writes,omitempty"`
}

func (m identity) source() string { return "127.0.0.1:" + m.Export }
func (m identity) key() (key [32]byte) {
	hex.Decode(key[:], []byte(m.Key))
	return key
}

const (
	identityFile = "mount-identity"
	repliesFile  = "mount-replies"
	writesFile   = "mount-writes"
	// The same two files after a mount that ended with bytes left in them.
	unsavedIdentity = "unsaved-identity"
	unsavedFile     = "unsaved-writes"
)

// verifier stays the same for the whole mount, because no accepted write is
// lost with a helper. A mount from a helper without that log had another one.
func (m identity) verifier() (v [8]byte) {
	key := m.key()
	sum := sha256.Sum256(append([]byte("volumi write verifier\n"), key[:]...))
	copy(v[:], sum[:])
	return v
}

func (m *identity) openWrites(journal string) (*nfs3.WriteLog, error) {
	tip, err := writequeue.Tip(filepath.Join(journal, "pending-writes"))
	if err != nil {
		return nil, err
	}
	name := filepath.Join(journal, writesFile)
	if m.Writes {
		return nfs3.OpenWriteLog(name, m.key(), tip)
	}
	log, err := nfs3.CreateWriteLog(name, m.key(), tip)
	if err == nil {
		m.Writes = true
		if err = m.save(journal); err != nil {
			return nil, errors.Join(err, log.Close())
		}
	}
	return log, err
}

// openReplies must run before anything answers for the mount. After "retry
// later" the kernel repeats a call under another number, and its first answer
// could not be found any more.
func (m *identity) openReplies(journal string, readOnly bool) (*nfs3.ReplyLog, error) {
	tip, err := writequeue.Tip(filepath.Join(journal, "pending-writes"))
	if err != nil {
		return nil, err
	}
	name := filepath.Join(journal, repliesFile)
	if m.Replies {
		return nfs3.OpenReplyLog(name, m.key(), tip, readOnly)
	}
	if readOnly {
		return nil, nil
	}
	log, err := nfs3.CreateReplyLog(name, m.key(), tip)
	if err == nil {
		m.Replies = true
		if err = m.save(journal); err != nil {
			return nil, errors.Join(err, log.Close())
		}
	}
	return log, err
}

func loadIdentity(journal string) (identity, error) {
	return readIdentity(filepath.Join(journal, identityFile))
}

func readIdentity(name string) (m identity, err error) {
	info, err := os.Lstat(name)
	if err != nil {
		return m, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 4096 {
		return m, bridge.ErrJournal
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		return m, err
	}
	if json.Unmarshal(raw, &m) != nil || !validID(m.Key, 64) || m.Port <= 0 || m.Port > 65535 || !strings.HasPrefix(m.Export, "/") {
		return m, bridge.ErrJournal
	}
	return m, nil
}

func (m identity) save(journal string) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(journal, identityFile+"-*") // 0600
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	if err = os.Rename(f.Name(), filepath.Join(journal, identityFile)); err != nil {
		return err
	}
	return syncPath(journal)
}

func syncPath(name string) error {
	dir, err := os.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// open reports whether this mount was never closed and may still exist.
func (m identity) open() bool {
	boot, err := bootID()
	return err != nil || m.Boot == boot
}

// closeIdentity records the end of a mount, after which handles may go stale.
// Accepted bytes that never reached the journal, because it was full when
// somebody gave the mount up, are kept for recoverUnsaved.
func closeIdentity(journal string) error {
	at := func(name string) string { return filepath.Join(journal, name) }
	id, err := loadIdentity(journal)
	if err != nil {
		return err
	}
	left, log, err := leftover(journal, writesFile, identityFile)
	keep := left != nil && left.Leftover() > 0
	if errors.Is(err, nfs3.ErrReplyLog) && !id.open() {
		// A power cut can tear the log, which is not synced for each write. No
		// program was told that those bytes are safe. Keep it for a person.
		fmt.Fprintln(os.Stderr, "unsaved writes from before the restart are damaged, kept in", writesFile+"-damaged")
		if err = os.Rename(at(writesFile), at(writesFile+"-damaged")); err != nil {
			return err
		}
	} else if err != nil {
		// The mount is gone all the same. noUnsaved looks again.
		fmt.Fprintln(os.Stderr, "unsaved writes cannot be checked now:", err)
		keep = true
	}
	if log != nil {
		if err = log.Close(); err != nil {
			return err
		}
	}
	if keep {
		// A missing file was already renamed, before an interruption.
		if err = syncPath(at(writesFile)); err == nil {
			err = os.Rename(at(writesFile), at(unsavedFile))
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		// Second: without the log this name would promise bytes that are gone.
		err = os.Rename(at(identityFile), at(unsavedIdentity))
	} else {
		err = os.Remove(at(identityFile))
	}
	if err != nil {
		return err
	}
	for _, name := range []string{repliesFile, writesFile} {
		if err := os.Remove(at(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return syncPath(journal)
}

// leftover reads the accepted writes of a mount that has ended.
func leftover(journal, writes, identity string) (*nfs3.WorksetBackend, *nfs3.WriteLog, error) {
	id, err := readIdentity(filepath.Join(journal, identity))
	if err != nil || !id.Writes {
		return nil, nil, err
	}
	tip, err := writequeue.Tip(filepath.Join(journal, "pending-writes"))
	if err != nil {
		return nil, nil, err
	}
	name := filepath.Join(journal, writes)
	if _, err := os.Lstat(name); errors.Is(err, os.ErrNotExist) && writes == writesFile {
		// A crash inside closeIdentity, after the first rename.
		name = filepath.Join(journal, unsavedFile)
	}
	log, err := nfs3.OpenWriteLog(name, id.key(), tip)
	if err != nil {
		return nil, nil, err
	}
	b := nfs3.NewDetachedBackend(id.key())
	if err = b.EnableWriteLog(log); err != nil {
		return nil, nil, errors.Join(err, log.Close())
	}
	return b, log, nil
}

// noUnsaved keeps later changes from overtaking the ones still in the log.
func noUnsaved(journal string) error {
	b, log, err := leftover(journal, unsavedFile, unsavedIdentity)
	if errors.Is(err, os.ErrNotExist) {
		if _, err := os.Lstat(filepath.Join(journal, unsavedIdentity)); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	if err == nil {
		err = log.Close()
		if err == nil && b.Leftover() == 0 {
			return dropUnsaved(journal)
		}
	}
	return errors.Join(errors.New("saved files of the last mount wait in the journal, use --recover-only first"), err)
}
func dropUnsaved(journal string) error {
	return errors.Join(os.Remove(filepath.Join(journal, unsavedIdentity)), os.Remove(filepath.Join(journal, unsavedFile)))
}

// recoverUnsaved moves those bytes into the journal as it gets room.
func recoverUnsaved(ctx context.Context, set *bridge.WorkingSet, journal string) error {
	if id, err := loadIdentity(journal); err == nil && !id.open() { // the Mac restarted
		if err = closeIdentity(journal); err != nil {
			return err
		}
	}
	if noUnsaved(journal) == nil {
		return nil
	}
	b, log, err := leftover(journal, unsavedFile, unsavedIdentity)
	if err != nil {
		return err
	}
	defer log.Close()
	b.Attach(set)
	for {
		progress := set.Progress()
		if err = b.Drain(ctx); err == nil {
			break
		}
		select {
		case <-progress:
		case <-ctx.Done():
			return errors.Join(bridge.ErrPending, err)
		}
	}
	return dropUnsaved(journal)
}

// presence is what one helper has seen of its client.
type presence struct {
	mu   sync.Mutex
	open int
	last time.Time
}

func (p *presence) connected(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.open += n
	p.last = time.Now()
}
func (p *presence) quiet() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.open == 0 && time.Since(p.last) > silence
}

// silence is longer than a kernel client waits before it asks again.
var silence = 75 * time.Second

// attached reports whether the kernel still has this mount. When the table
// cannot be read the answer is yes, because stopping is what does harm.
var attached = func(source string) bool {
	list, err := mountSources()
	return err != nil || slices.Contains(list, source)
}

// detached closes once ctx has ended and the mount is gone. A mount leaves the
// table when its unmount begins, while the kernel still writes, so its goodbye
// or a long silence is needed as well.
func detached(ctx context.Context, source string, rpc *nfs3.RPC, client *presence) <-chan struct{} {
	busy := func() bool { return attached(source) || !rpc.Unmounted() && !client.quiet() }
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		<-ctx.Done()
		if busy() {
			fmt.Fprintln(os.Stderr, "exit deferred until the volume is unmounted")
		}
		for busy() {
			time.Sleep(100 * time.Millisecond)
		}
	}()
	return gone
}

var noReply any = struct{}{}

func answerControl(pipe io.Reader, reply func(command string) any, out io.Writer) {
	scan := bufio.NewScanner(pipe)
	scan.Buffer(make([]byte, 128), 128)
	for scan.Scan() {
		body := reply(scan.Text())
		if body == noReply {
			continue
		}
		if body == nil || json.NewEncoder(out).Encode(body) != nil {
			return
		}
	}
}

// runWorker is one helper on the supervisor's socket. A resumed one answers
// "retry later" at once and attaches the files when it can open them.
func runWorker(asked context.Context, finish func(), connect func() (*bridge.Client, error), journal, volumeName string, resume, moved, trace bool, pipe io.Reader, out io.Writer) (runErr error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	socket, err := net.FileListener(os.NewFile(3, "listener"))
	if err != nil {
		return err
	}
	listener, ok := socket.(*net.TCPListener)
	if !ok {
		return os.ErrInvalid
	}
	defer listener.Close()

	open := func(ctx context.Context) (*bridge.WorkingSet, error) {
		c, err := connect()
		if err != nil {
			return nil, err
		}
		return bridge.OpenClientSet(ctx, c, journal, moved)
	}
	var id identity
	var replies *nfs3.ReplyLog
	var writes *nfs3.WriteLog
	var set *bridge.WorkingSet
	var backend *nfs3.WorksetBackend
	var ended atomic.Bool
	defer func() {
		// Last of all, so that a failure before it keeps the mount resumable.
		if ended.Load() && runErr == nil {
			runErr = closeIdentity(journal)
		}
	}()
	defer func() {
		if set != nil {
			body, _ := json.Marshal(statusOf(set, backend.Unsaved()))
			fmt.Fprintf(os.Stderr, "local_first_exit %s\n", body)
			runErr = errors.Join(runErr, set.Close())
		}
	}()
	if resume {
		if id, err = loadIdentity(journal); err != nil {
			return err
		}
		if replies, err = id.openReplies(journal, false); err != nil {
			return errors.Join(errStuck, err)
		}
		if writes, err = id.openWrites(journal); err != nil {
			return errors.Join(errStuck, err)
		}
	} else {
		if set, err = open(asked); err != nil {
			return err
		}
		if id.Export, err = newExport(volumeName); err != nil {
			return err
		}
		key, err := newExport("")
		if err != nil {
			return err
		}
		id.Key, id.Port = key[1:], listener.Addr().(*net.TCPAddr).Port
		if id.Boot, err = bootID(); err != nil {
			return err
		}
		if replies, err = id.openReplies(journal, false); err != nil { // saves id
			return err
		}
		if writes, err = id.openWrites(journal); err != nil {
			return err
		}
	}
	defer replies.Close()
	defer writes.Close()
	backend = nfs3.NewDetachedBackend(id.key())
	rpc, report, err := localRPC(backend, id.Export, id.verifier(), trace, nil)
	if err != nil {
		return err
	}
	defer report()
	if err = errors.Join(rpc.EnableReplyLog(replies), backend.EnableWriteLog(writes)); err != nil {
		return errors.Join(errStuck, err)
	}
	go rpc.SaveIdle(ctx)
	client := new(presence)
	if resume {
		client.connected(0) // give the kernel time to come back
	}
	go func() {
		select {
		case <-detached(asked, id.source(), rpc, client):
			ended.Store(true)
			cancel()
		case <-ctx.Done():
		}
	}()

	var opening sync.WaitGroup
	var openErr error
	if resume {
		rpc.Resume()
		opening.Add(1)
		go func() {
			defer opening.Done()
			for delay := time.Second; ; delay = min(2*delay, 15*time.Second) {
				s, err := open(ctx)
				if err == nil {
					set = s
					backend.Attach(s)
					go keepConnected(ctx, s)
					return
				}
				if ctx.Err() != nil {
					return
				}
				if !errors.Is(err, bridge.ErrUnreachable) {
					openErr = err
					for _, refusal := range []error{bridge.ErrJournal, bridge.ErrConflict, bridge.ErrMoved, bridge.ErrUpstream} {
						if errors.Is(err, refusal) {
							openErr = errors.Join(errStuck, err)
						}
					}
					cancel()
					return
				}
				fmt.Fprintln(os.Stderr, "volume is waiting for the server")
				select {
				case <-ctx.Done():
				case <-time.After(delay):
				}
			}
		}()
	} else {
		backend.Attach(set)
		go keepConnected(ctx, set)
		if err := json.NewEncoder(out).Encode(startup{id.source(), id.Port}); err != nil {
			return err
		}
	}
	go answerControl(pipe, func(command string) any {
		switch command {
		case "sync-status":
			if s := backend.Set(); s != nil {
				return statusOf(s, backend.Unsaved())
			}
			return syncStatus{State: "recovering"}
		case "abandon":
			backend.Abandon()
			return map[string]bool{"abandoned": true}
		case "finish":
			finish()
			return noReply
		}
		return nil
	}, out)
	err = serveListener(ctx, cancel, listener, rpc, client)
	opening.Wait()
	return errors.Join(err, openErr, backend.Drain(context.Background()))
}

// errStuck means that the journal or the server refused this drive. Another
// try costs nothing, but a person has to know that waiting will not help.
var errStuck = errors.New("the drive cannot continue by itself")

const stuckExit = 3

// A helper that keeps dying is started ever less often. One that lived this
// long was not part of such a series.
var calm = 10 * time.Second

type supervisor struct {
	journal, secret string
	args            []string

	mu        sync.Mutex
	current   *helper
	holding   *nfs3.WorksetBackend
	abandoned bool
	stuck     bool // the last helper ended with errStuck
}

// helper is a running worker process.
type helper struct {
	in     io.WriteCloser
	lines  chan string
	exited chan struct{}
	err    error
	cmd    *exec.Cmd
}

func (s *supervisor) start(mode string, listener *net.TCPListener) (*helper, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	socket, err := listener.File()
	if err != nil {
		return nil, err
	}
	defer socket.Close()
	h := &helper{lines: make(chan string), exited: make(chan struct{})}
	h.cmd = exec.Command(self, append(slices.Clone(s.args), "--worker", mode, "--parent-pid", fmt.Sprint(os.Getpid()))...)
	h.cmd.Stderr, h.cmd.ExtraFiles = os.Stderr, []*os.File{socket}
	out, err := h.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if h.in, err = h.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if err = h.cmd.Start(); err != nil {
		return nil, err
	}
	if _, err = io.WriteString(h.in, s.secret); err != nil { // fits the pipe
		fmt.Fprintln(os.Stderr, "helper did not read its input:", err)
	}
	go func() {
		scan := bufio.NewScanner(out)
		for scan.Scan() {
			h.lines <- scan.Text()
		}
		close(h.lines)
		h.err = h.cmd.Wait()
		close(h.exited)
	}()
	return h, nil
}

// control forwards one command to the helper, or answers for it.
func (s *supervisor) control(command string) any {
	if command != "sync-status" && command != "abandon" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if command == "abandon" {
		s.abandoned = true
		if s.holding != nil {
			s.holding.Abandon()
		}
	}
	if s.current != nil {
		if _, err := io.WriteString(s.current.in, command+"\n"); err == nil {
			if line, ok := <-s.current.lines; ok {
				if s.stuck && line == recovering {
					return syncStatus{State: "blocked"}
				}
				return json.RawMessage(line)
			}
		}
	}
	if command == "abandon" {
		return map[string]bool{"abandoned": true}
	}
	if s.stuck {
		return syncStatus{State: "blocked"}
	}
	return syncStatus{State: "recovering"}
}

var recovering = func() string {
	line, _ := json.Marshal(syncStatus{State: "recovering"})
	return string(line)
}()

// hold answers for the files itself, so the port is never dead. It returns
// true when the mount is gone, or false after pause. A pause of zero is for
// good: after an abandon no helper is tried again. The client outlasts one
// hold, because its silence can be longer than any pause.
func (s *supervisor) hold(asked context.Context, pause time.Duration, listener *net.TCPListener, id identity, client *presence) (bool, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Handing the socket to a helper can leave it blocking, and then the
	// deadline that ends this hold would be ignored.
	raw, err := listener.SyscallConn()
	if err != nil {
		return false, err
	}
	var failed error
	if err = errors.Join(raw.Control(func(fd uintptr) { failed = syscall.SetNonblock(int(fd), true) }), failed); err != nil {
		return false, err
	}
	backend := nfs3.NewDetachedBackend(id.key())
	rpc, _, err := localRPC(backend, id.Export, id.verifier(), false, nil)
	if err != nil {
		return false, err
	}
	rpc.Resume()
	if m, err := loadIdentity(s.journal); err == nil {
		id.Replies = m.Replies
	}
	replies, err := id.openReplies(s.journal, true)
	if err == nil && replies != nil {
		defer replies.Close()
		err = rpc.EnableReplyLog(replies)
	}
	if err != nil {
		// shortcut: without the log a repeated call loses its first answer here.
		// Leave such calls unanswered if a broken journal ever proves temporary.
		fmt.Fprintln(os.Stderr, "saved replies are unavailable:", err)
	}
	s.mu.Lock()
	s.holding = backend
	if s.abandoned {
		backend.Abandon()
	}
	s.mu.Unlock()
	if pause > 0 {
		defer time.AfterFunc(pause, cancel).Stop()
	}
	var gone atomic.Bool
	go func() {
		select {
		case <-detached(asked, id.source(), rpc, client):
			gone.Store(true)
			cancel()
		case <-ctx.Done():
		}
	}()
	err = serveListener(ctx, cancel, listener, rpc, client)
	return gone.Load(), errors.Join(err, listener.SetDeadline(time.Time{}))
}

func (s *supervisor) set(h *helper) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current, s.holding = h, nil
	if h != nil && s.abandoned { // while it started
		if _, err := io.WriteString(h.in, "abandon\n"); err == nil {
			<-h.lines
		}
	}
}
func (s *supervisor) gaveUp() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.abandoned
}

func (s *supervisor) run(ctx context.Context, resume bool, pipe io.Reader, out io.Writer) error {
	id, err := loadIdentity(s.journal)
	switch {
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return err
	case resume && (err != nil || !id.open()):
		return errors.New("no mount to resume")
	case !resume && err == nil && id.open():
		return errors.New("the last mount of this journal was not closed, use --resume-mount")
	}
	if !resume {
		if err == nil { // the Mac restarted
			if err = closeIdentity(s.journal); err != nil {
				return err
			}
		}
		if err = noUnsaved(s.journal); err != nil {
			return err
		}
	}
	address := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
	mode := "fresh"
	if resume {
		address.Port, mode = id.Port, "resume"
	}
	listener, err := net.ListenTCP("tcp4", address) // fails while an old helper lives
	if err != nil {
		return err
	}
	defer listener.Close()
	h, err := s.start(mode, listener)
	if err != nil {
		return err
	}
	if !resume {
		line, ok := "", false
		select {
		case line, ok = <-h.lines:
		case <-ctx.Done():
			h.cmd.Process.Signal(syscall.SIGTERM)
			line, ok = <-h.lines
		}
		if !ok {
			<-h.exited
			return errors.Join(errors.New("helper did not start"), h.err)
		}
		if id, err = loadIdentity(s.journal); err != nil {
			return err
		}
		if _, err = fmt.Fprintln(out, line); err != nil {
			return err
		}
	} else if err = json.NewEncoder(out).Encode(startup{id.source(), id.Port}); err != nil {
		return err
	}
	s.set(h)
	go answerControl(pipe, s.control, out)

	client := new(presence)
	began, pause := time.Now(), time.Duration(0)
	for {
		if h != nil {
			select {
			case <-h.exited:
			case <-ctx.Done():
				// Not a signal: one sent before the helper handles it would kill
				// it. The helper still waits for the unmount.
				io.WriteString(h.in, "finish\n")
				<-h.exited
			}
			if h.err == nil {
				return nil // only after the mount is gone
			}
			fmt.Fprintln(os.Stderr, "helper died before the unmount:", h.err)
			s.mu.Lock()
			s.stuck = h.cmd.ProcessState.ExitCode() == stuckExit
			s.mu.Unlock()
		}
		s.set(nil)
		if time.Since(began) > calm {
			pause = 0
		}
		if pause == 0 {
			client.connected(0) // that helper may have heard from the client
		}
		if s.gaveUp() {
			pause = 0
		}
		if pause > 0 || s.gaveUp() {
			gone, err := s.hold(ctx, pause, listener, id, client)
			if err != nil {
				return err
			}
			if gone {
				return closeIdentity(s.journal)
			}
			if s.gaveUp() {
				continue
			}
		}
		pause = min(max(2*pause, 100*time.Millisecond), time.Minute)
		began = time.Now()
		if h, err = s.start("resume", listener); err != nil {
			fmt.Fprintln(os.Stderr, "helper did not start:", err)
			h = nil
			continue
		}
		s.set(h)
	}
}
