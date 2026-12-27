// volumi-nfs is an isolated synthetic client adapter. It never registers with
// rpcbind. The startup source is a temporary capability, not safe for logs.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"

	"syscall"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/nfs3"
	"volumi.local/server/writequeue"
)

type startup struct {
	Source string `json:"source"`
	Port   int    `json:"port"`
}

func endpointOK(endpoint string) bool {
	addr, err := netip.ParseAddrPort(strings.TrimPrefix(endpoint, "http://"))
	return err == nil && addr.Addr().String() == "127.0.0.1" && addr.Port() != 0 && endpoint == "http://"+addr.String()
}

func validID(value string, n int) bool {
	if len(value) != n || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func inputLine(ctx context.Context, pipe *bufio.Reader, limit int, token bool) (string, error) {
	result := make(chan string, 1)
	go func() {
		raw, err := pipe.ReadSlice('\n')
		// Preserve the original ScanLines token framing (CRLF or final
		// EOF), without consuming the first byte of a pipelined command.
		if token && (err == nil || err == io.EOF) && len(raw) <= limit+2 {
			result <- strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
			return
		}
		if err != nil || len(raw) < 2 || len(raw) > limit+1 {
			result <- ""
			return
		}
		result <- string(raw[:len(raw)-1])
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(10 * time.Second):
		return "", errors.New("helper input timeout")
	case line := <-result:
		if line == "" {
			return "", errors.New("invalid helper input")
		}
		return line, nil
	}
}

func readToken(ctx context.Context, in io.Reader) (string, error) {
	line, err := inputLine(ctx, bufio.NewReader(in), 64, true)
	if err != nil {
		return "", err
	}
	if !validID(line, 64) {
		return "", errors.New("invalid device token")
	}
	return line, nil
}

func readLeaf(ctx context.Context, pipe *bufio.Reader) ([]byte, error) {
	line, err := inputLine(ctx, pipe, 8192, false)
	if err != nil {
		return nil, err
	}
	leaf, err := base64.StdEncoding.Strict().DecodeString(line)
	if err != nil || base64.StdEncoding.EncodeToString(leaf) != line {
		return nil, errors.New("invalid leaf encoding")
	}
	return leaf, nil
}

func endpointForMode(endpoint string, tailnet bool) bool {
	if tailnet {
		return bridge.TestTailnetEndpoint(endpoint)
	}
	return endpointOK(endpoint)
}

func watchParent(ctx context.Context, parent int, stop context.CancelFunc) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if os.Getppid() != parent {
				stop()
				return
			}
		}
	}
}

// Session totals include dispatched NFS calls only. Timing begins after RPC
// authentication and replay lookup, excluding any wait for the RPC mutex.
type procedureStats struct {
	Calls, Nonzero, FirstStatus, FirstNonzeroCall uint64
	TotalUS, MaxUS, ArgumentBytes, ReplyBytes     uint64
	AcceptedWriteBytes                            uint64
}

// Keep a bounded window of mutations only. Handles are compared in memory
// and never serialized. A preceding rename/remove is context, not causation.
type traceMutation struct {
	Seq, US      uint64
	Proc, Status uint32
	SameHandle   bool
	handle       [32]byte
}
type traceStats struct {
	recent     [32]traceMutation
	cursor     uint64
	faults     [][]traceMutation
	mu         sync.Mutex
	calls      uint64
	procedures [22]procedureStats
}

func (t *traceStats) observe(proc uint32, args, reply []byte, elapsed time.Duration) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls++
	if proc >= uint32(len(t.procedures)) {
		return t.calls
	}
	p := &t.procedures[proc]
	p.Calls++
	p.ArgumentBytes += uint64(len(args))
	p.ReplyBytes += uint64(len(reply))
	us := uint64(elapsed.Microseconds())
	p.TotalUS += us
	p.MaxUS = max(p.MaxUS, us)
	status := uint32(5)
	if len(reply) >= 4 {
		status = binary.BigEndian.Uint32(reply)
	}
	if proc == 2 || (proc >= 7 && proc <= 15) || proc == 21 {
		event := traceMutation{Seq: t.calls, US: us, Proc: proc, Status: status}
		valid := len(args) >= 36 && binary.BigEndian.Uint32(args) == 32
		if valid {
			copy(event.handle[:], args[4:36])
		}
		if status != 0 && (proc == 7 || proc == 21) && len(t.faults) < 8 {
			window := make([]traceMutation, 0, len(t.recent)+1)
			for i := t.cursor - min(t.cursor, uint64(len(t.recent))); i < t.cursor; i++ {
				prev := t.recent[i%uint64(len(t.recent))]
				prev.SameHandle = valid && event.handle != [32]byte{} && prev.handle == event.handle
				window = append(window, prev)
			}
			t.faults = append(t.faults, append(window, event))
		}
		t.recent[t.cursor%uint64(len(t.recent))] = event
		t.cursor++
	}
	if status != 0 {
		if p.Nonzero == 0 {
			p.FirstNonzeroCall = t.calls
			p.FirstStatus = uint64(status)
		}
		p.Nonzero++
	} else if proc == 7 && len(args) >= 56 && binary.BigEndian.Uint32(args) == 32 {
		p.AcceptedWriteBytes += uint64(binary.BigEndian.Uint32(args[44:]))
	}
	return t.calls
}

// Runs after all RPC sessions finish. Keep individual records small as stderr
// may be shared with the HTTP server. No arguments or file handles are logged.
func (t *traceStats) report(c *bridge.Client) {
	for _, window := range t.faults {
		for _, event := range window {
			body, _ := json.Marshal(event)
			fmt.Fprintf(os.Stderr, "nfs_fault end=%d %s\n", window[len(window)-1].Seq, body)
		}
	}
	for proc, p := range t.procedures {
		if p.Calls > 0 {
			body, _ := json.Marshal(p)
			fmt.Fprintf(os.Stderr, "nfs_summary proc=%d %s\n", proc, body)
		}
	}
	if c == nil {
		return
	}
	body, _ := json.Marshal(c.CacheStats())
	fmt.Fprintf(os.Stderr, "bridge_summary %s\n", body)
}

// Only the parent gets this pipe. A snapshot never touches the journal,
// performs I/O on the drive or grants retry rights on a read-only mount.
func serveControl(ctx context.Context, pipe io.Reader, out io.Writer, c *bridge.Client, readOnly bool) {
	scan := bufio.NewScanner(pipe)
	scan.Buffer(make([]byte, 128), 128)
	for scan.Scan() && ctx.Err() == nil {
		if scan.Text() == "drive-stats" {
			if json.NewEncoder(out).Encode(c.MountedStats()) != nil {
				return
			}
			continue
		}
		if scan.Text() == "cache-stats" {
			stats := c.CacheStats()
			if json.NewEncoder(out).Encode(struct {
				Used  int `json:"used"`
				Limit int `json:"limit"`
			}{stats.CleanBytes, stats.HighBytes}) != nil {
				return
			}
			continue
		}
		id, ok := strings.CutPrefix(scan.Text(), "retry-pending ")
		if readOnly || !ok || !validID(id, 32) {
			return
		}
		if err := c.RetryID(ctx, id); err != nil {
			fmt.Fprintln(os.Stderr, "pending operation unresolved")
		}
	}
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) (runErr error) {
	flags := flag.NewFlagSet("volumi-nfs", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	tailnet := flags.Bool("test-tailnet-tls", false, "private synthetic HTTPS only, standard base64 public leaf PEM before token on stdin")
	volumeName := flags.String("volume-name", "", "optional private mount display name")
	endpoint := flags.String("server", "", "numeric loopback HTTP endpoint or explicit test tailnet HTTPS")
	workspace := flags.String("workspace", "", "synthetic workspace ID")
	journal := flags.String("journal", "", "private journal path")
	recoverOnly := flags.Bool("recover-only", false, "verify an existing detached journal without listening")
	retain := flags.String("inspect-conflict", "", "verify preserved conflict after normal detach")
	retry := flags.String("retry-pending", "", "explicitly approved pending ID for recovery")
	metadata := flags.Bool("test-metadata", false, "exclusive loopback metadata window")
	queued := flags.Bool("test-queue", false, "bounded synthetic spool, requires matching held server")
	replay := flags.Bool("replay-queue", false, "detached synthetic FIFO recovery only")
	hold := flags.Bool("test-hold", false, "exclusive synthetic mount, fences store on helper loss")
	exclusive := flags.Bool("exclusive", false, "strict mount as the only writer, answers names and attributes from memory")
	localFirst := flags.Bool("local-first", false, "synthetic mount where fsync means saved on this Mac, see sync-status")
	supervised := flags.Bool("supervise", false, "with local-first, keep the mount answered when the helper dies")
	resume := flags.Bool("resume-mount", false, "with supervise, continue a mount that is still attached but has no helper")
	worker := flags.String("worker", "", "internal, started by supervise only")
	moved := flags.Bool("server-moved", false, "with local-first, owner confirmed the same server has a new address or certificate")
	release := flags.Bool("release", false, "with local-first and recover-only, return a fully synced, unmounted drive to normal writers")
	control := flags.Bool("control", false, "read cache queries and writable retry confirmations from inherited pipe")
	trace := flags.Bool("trace", false, "bounded procedure and status diagnostics")
	ro := flags.Bool("read-only", false, "reject mutation procedures")
	parent := flags.Int("parent-pid", 0, "required direct parent")
	if flags.Parse(args) != nil || flags.NArg() != 0 || *parent <= 1 || *parent != os.Getppid() || os.Geteuid() == 0 ||
		!endpointForMode(*endpoint, *tailnet) || !validID(*workspace, 32) || !filepath.IsAbs(*journal) {
		return errors.New("expected a non-root synthetic session with --server --workspace --journal --parent-pid")
	}
	if (*metadata && (!*queued || (!*control && !*recoverOnly))) || (*replay && (!*queued || !*recoverOnly)) || (*queued && (!*hold || *ro || *retry != "" || *retain != "" || *tailnet || (*control && *recoverOnly))) {
		return errors.New("queue requires an isolated held loopback writer")
	}
	if *exclusive && (*hold || *queued || *localFirst || *ro || *retry != "" || *retain != "") {
		return errors.New("exclusive requires a writable strict mount")
	}
	if *release && (!*localFirst || !*recoverOnly) {
		return errors.New("release requires --local-first --recover-only")
	}
	if (*moved && !*localFirst) || (*localFirst && (*hold || *queued || *ro || *retry != "" || *retain != "" || *control == *recoverOnly)) {
		return errors.New("local-first requires its own journal and either --control or --recover-only")
	}
	if (*supervised || *worker != "") && (!*localFirst || *recoverOnly) || *supervised && *worker != "" || *resume && !*supervised ||
		*worker != "" && *worker != "fresh" && *worker != "resume" {
		return errors.New("supervise requires local-first with --control")
	}
	if *volumeName != "" && (!*tailnet || *recoverOnly || !nfs3.ValidVolumeName(*volumeName)) {
		return errors.New("invalid private mount name")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go watchParent(ctx, *parent, cancel)
	// A log or status write to a reader that is gone must not end a mount.
	signal.Ignore(syscall.SIGPIPE)
	if *retain != "" && (!*recoverOnly || *retry != "" || !validID(*retain, 32)) {
		return errors.New("invalid inspection")
	}
	if *recoverOnly {
		if _, err := bridge.Status(*journal, *workspace); err != nil {
			return err
		}
	} else if *retry != "" {
		return errors.New("invalid recovery mode")
	}
	pipe := bufio.NewReaderSize(in, 8193)
	var leaf []byte
	if *tailnet {
		var err error
		leaf, err = readLeaf(ctx, pipe)
		if err != nil {
			return err
		}
	}
	token, err := readToken(ctx, pipe)
	if err != nil {
		return err
	}
	connect := func() (*bridge.Client, error) {
		if *tailnet {
			return bridge.NewTestTailnet(*endpoint, *workspace, token, leaf)
		}
		return bridge.New(*endpoint, *workspace, token)
	}
	if *supervised {
		secret := token + "\n"
		if *tailnet {
			secret = base64.StdEncoding.EncodeToString(leaf) + "\n" + secret
		}
		forward := []string{"--local-first", "--control", "--server", *endpoint, "--workspace", *workspace, "--journal", *journal,
			"--volume-name", *volumeName, fmt.Sprint("--test-tailnet-tls=", *tailnet), fmt.Sprint("--server-moved=", *moved), fmt.Sprint("--trace=", *trace)}
		s := supervisor{journal: *journal, secret: secret, args: forward}
		return s.run(ctx, *resume, pipe, out)
	}
	if *worker != "" {
		return runWorker(ctx, cancel, connect, *journal, *volumeName, *worker == "resume", *moved, *trace, pipe, out)
	}
	c, err := connect()
	if err != nil {
		return err
	}
	defer c.Close()
	if *release {
		if id, err := loadIdentity(*journal); err == nil && id.open() || err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.New("the last mount of this journal was not closed, unmount it first")
		}
		if err := noUnsaved(*journal); err != nil {
			return err
		}
		if err := bridge.ReleaseSet(ctx, c, *journal, *moved); err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(map[string]bool{"released": true})
	}
	if *localFirst {
		return runLocalFirst(ctx, cancel, c, *journal, *volumeName, *moved, *recoverOnly, *trace, *parent, pipe, out)
	}
	if *retain != "" {
		state, id, err := bridge.PendingID(*journal, *workspace)
		if err != nil || state != "conflict" || id != *retain {
			return bridge.ErrConflict
		}
		if err = c.Open(ctx, *journal, false); !errors.Is(err, bridge.ErrConflict) {
			return bridge.ErrJournal
		}
		rev, err := c.CheckRetainedConflict(ctx, id)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(map[string]any{"revision": rev, "stable": true, "retained": id})
	}
	var q *writequeue.Queue
	if *queued {
		q, err = openQueue(ctx, c, *journal, *workspace, *replay)
		if err != nil {
			return err
		}
		defer func() { runErr = errors.Join(runErr, q.Close()) }()
	} else if *exclusive {
		// The first client only checked the address and the certificate.
		held, err := bridge.OpenExclusive(ctx, connect, *journal)
		if err != nil {
			return err
		}
		defer held.Close()
		c = held
		defer func() {
			// As below. Without the server the next mount continues this hold.
			finish, done := context.WithTimeout(context.Background(), 42*time.Second)
			defer done()
			runErr = errors.Join(runErr, c.Settle(finish), c.ReleaseDurableHold(finish, *journal))
		}()
	} else if err := c.Open(ctx, *journal, false); err != nil {
		if !errors.Is(err, bridge.ErrPending) || !validID(*retry, 32) {
			return err
		}
		if err := c.RetryID(ctx, *retry); err != nil {
			return err
		}
	}
	rev, err := c.Revision(ctx)
	if err != nil {
		return err
	}
	if err := c.Stable(ctx, rev); err != nil {
		return err
	}
	if *recoverOnly {
		if q != nil {
			if err := verifyQueue(q); err != nil {
				return err
			}
			// Retain ownership even after successful detached replay.
			return json.NewEncoder(out).Encode(map[string]any{"revision": rev, "stable": true, "held": true})
		}
		return json.NewEncoder(out).Encode(map[string]any{"revision": rev, "stable": true})
	}
	if *hold && q == nil {
		granted, err := c.AcquireHold(ctx)
		if err != nil {
			return err
		}
		// A writer could have advanced the head while acquisition was draining.
		if granted != rev {
			if err := c.Stable(ctx, granted); err != nil {
				return err
			}
		}
		defer func() {
			// Deferred after all RPC goroutines stop. A pending request keeps the fence.
			finish, done := context.WithTimeout(context.Background(), 42*time.Second)
			defer done()
			if state, err := c.VerifiedState(); err != nil || state != "idle" {
				runErr = bridge.ErrJournal
				return
			}
			head, err := c.Revision(finish)
			if err != nil {
				runErr = err
				return
			}
			if err := c.Stable(finish, head); err != nil {
				runErr = err
				return
			}
			if err := c.ReleaseHold(finish); err != nil {
				runErr = err
			}
		}()
	}
	// A stop is only a request while the volume is mounted, see serveMount.
	asked := ctx
	ctx, cancel = context.WithCancel(context.WithoutCancel(asked))
	defer cancel()
	backend, root, err := nfs3.NewDriveBackend(ctx, c)
	if err != nil {
		return err
	}
	if q == nil {
		backend.EnableRoomCheck()
	}
	if q != nil {
		if *metadata {
			if err := c.EnableMetadataWindow(); err != nil {
				return err
			}
		} else if err := backend.EnableLocalWrites(q); err != nil {
			return err
		}
		defer func() {
			// Runs after session workers exit. Do not let a canceled RPC
			// tear down the queue beneath a bounded uploader.
			runErr = errors.Join(runErr, backend.Drain(context.Background()), verifyQueue(q))
			if *metadata {
				if state, err := c.VerifiedState(); err != nil || state != "idle" {
					runErr = errors.Join(runErr, bridge.ErrJournal)
				}
			}
		}()
	}
	service := nfs3.Service{Backend: backend, UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), Stable: true}
	var nonce [32]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return err
	}
	if _, err = rand.Read(service.Verifier[:]); err != nil {
		return err
	}
	export := "/" + hex.EncodeToString(nonce[:])
	if *volumeName != "" {
		export += "/" + *volumeName
	}
	call := service.Call
	if *ro {
		call = nfs3.ReadOnly(call)
	}
	var traced traceStats
	if *trace {
		defer traced.report(c)
		if *hold {
			defer func() {
				hits, negative, reads, charge, names := backend.HeldStats()
				fmt.Fprintf(os.Stderr, "held_hits=%d negatives=%d reads=%d metadata_bytes=%d root_names=%d\n", hits, negative, reads, charge, names)
			}()
		}
		defer func() {
			body, _ := json.Marshal(backend.CommitStats())
			fmt.Fprintf(os.Stderr, "commit_summary %s\n", body)
		}()
	}
	dispatch := func(ctx context.Context, proc uint32, args []byte) []byte {
		if !*trace {
			return call(ctx, proc, args)
		}
		start := time.Now()
		reply := call(ctx, proc, args)
		elapsed := time.Since(start)
		if seq := traced.observe(proc, args, reply, elapsed); seq <= 8192 && len(reply) >= 4 {
			detail := ""
			if len(args) >= 40 && binary.BigEndian.Uint32(args) == 32 {
				if proc == 8 {
					off := 40 + ((int(binary.BigEndian.Uint32(args[36:])) + 3) &^ 3)
					if off+4 <= len(args) {
						detail = fmt.Sprintf(" createHow=%d", binary.BigEndian.Uint32(args[off:]))
					}
				}
				if proc == 2 && len(args) >= 44 && binary.BigEndian.Uint32(args[36:]) == 1 {
					detail = fmt.Sprintf(" mode=%o", binary.BigEndian.Uint32(args[40:])&07777)
				}
			}
			if proc == 7 && len(args) >= 52 && binary.BigEndian.Uint32(args) == 32 {
				detail = fmt.Sprintf(" count=%d stability=%d", binary.BigEndian.Uint32(args[44:]), binary.BigEndian.Uint32(args[48:]))
			}
			fmt.Fprintf(os.Stderr, "proc=%d status=%d%s seq=%d elapsed_us=%d\n", proc, binary.BigEndian.Uint32(reply), detail, seq, elapsed.Microseconds())
		}
		return reply
	}
	rpc, err := nfs3.NewRPC(export, service.UID, root, dispatch)
	if err != nil {
		return err
	}
	rpc.EnableDarwinSetup()
	if *trace {
		defer func() {
			body, _ := json.Marshal(rpc.DispatchTiming())
			fmt.Fprintf(os.Stderr, "dispatch_summary %s\n", body)
		}()
	}
	if !*ro && service.Stable {
		rpc.EnableWriteBatching()
		rpc.EnableContiguousWrites(backend)
		if q == nil && !*hold && !*exclusive {
			rpc.EnableLanes(backend)
			if *trace {
				defer func() {
					body, _ := json.Marshal(rpc.LaneTiming())
					fmt.Fprintf(os.Stderr, "lane_summary %s\n", body)
				}()
			}
		}
		if *metadata {
			rpc.EnableCreateGroups(backend)
			if *trace {
				defer func() {
					groups, calls := rpc.CreateStats()
					fmt.Fprintf(os.Stderr, "create_groups %d calls %d\n", groups, calls)
				}()
			}
		}
		if *hold {
			rpc.EnableSmallFiles(backend, &service)
			if *trace {
				defer func() {
					batches, records, n, failed := rpc.SmallFileStats()
					fmt.Fprintf(os.Stderr, "small_batches=%d records=%d bytes=%d failed=%d\n", batches, records, n, failed)
				}()
			}
		}
		if *trace {
			defer func() {
				batches, records := rpc.WriteBatchStats()
				fmt.Fprintf(os.Stderr, "write_batches=%d batched_records=%d\n", batches, records)
			}()
		}
	}
	var answer func()
	if *control && q != nil {
		answer = func() {
			scan := bufio.NewScanner(pipe)
			scan.Buffer(make([]byte, 128), 128)
			for scan.Scan() && ctx.Err() == nil {
				if scan.Text() != "queue-idle" || json.NewEncoder(out).Encode(map[string]bool{"idle": backend.QueueIdle()}) != nil {
					return
				}
			}
		}
	} else if *control {
		answer = func() { serveControl(ctx, pipe, out, c, *ro || *hold || *exclusive) }
	}
	return serveMount(asked, ctx, cancel, rpc, export, *parent, out, answer)
}

// serveMount announces one loopback listener, then serves it until asked ends
// and the volume is no longer mounted. A kernel mount without its helper hangs
// Finder and cannot be unmounted, so the death of the app must not cause one.
// It returns after every session has stopped. answer owns the control pipe.
func serveMount(asked, ctx context.Context, cancel context.CancelFunc, rpc *nfs3.RPC, export string, parent int, out io.Writer, answer func()) error {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return err
	}
	defer listener.Close()
	if asked.Err() != nil || os.Getppid() != parent {
		return errors.New("parent exited")
	}
	source := "127.0.0.1:" + export
	if err = json.NewEncoder(out).Encode(startup{source, listener.Addr().(*net.TCPAddr).Port}); err != nil {
		return err
	}
	if answer != nil {
		go answer()
	}
	client := new(presence)
	go func() {
		select {
		case <-asked.Done():
			if attached(source) {
				<-detached(asked, source, rpc, client)
			}
			cancel()
		case <-ctx.Done():
		}
	}()
	return serveListener(ctx, cancel, listener, rpc, client)
}

// serveListener leaves the listener open, because a supervised one is shared.
func serveListener(ctx context.Context, cancel context.CancelFunc, listener *net.TCPListener, rpc *nfs3.RPC, client *presence) error {
	stop := context.AfterFunc(ctx, func() { listener.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	var sessions sync.WaitGroup
	defer sessions.Wait()
	defer cancel()
	slots := make(chan struct{}, 8)
	for {
		conn, err := listener.AcceptTCP()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if conn.RemoteAddr().(*net.TCPAddr).IP.String() != "127.0.0.1" {
			conn.Close()
			continue
		}
		select {
		case slots <- struct{}{}:
			sessions.Add(1)
			client.connected(1)
			go func() {
				defer sessions.Done()
				defer client.connected(-1)
				defer func() { <-slots }()
				// The RPC server closes malformed or timed-out sessions independently.
				_ = rpc.Serve(ctx, conn)
			}()
		default:
			conn.Close()
		}
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP, os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, errStuck) {
			os.Exit(stuckExit)
		}
		os.Exit(1)
	}
}
