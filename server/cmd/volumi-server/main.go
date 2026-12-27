package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"volumi.local/server/drive"
)

const usage = "volumi {version|init|serve|status|doctor|backup --to NEW_DIR|restore|pair create|pair revoke DEVICE} --data-dir DIR [--quota 5GiB] [--test-receipt-pages | --test-journal (fresh init only)] [--verify-stable REVISION (offline doctor)] [--listen 127.0.0.1:9443] [--parent-pid PID] [--test-tailnet-tls --test-peer IP [--test-identity NAME]] [--test-stdin-owner]"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "volumi:", err)
		os.Exit(1)
	}
}

func output(v any) error { return json.NewEncoder(os.Stdout).Encode(v) }

func run(args []string) error {
	if len(args) > 0 && args[0] == "service" {
		return serviceCommand(args[1:])
	}
	if len(args) == 0 {
		if guidedTTY(os.Stdin) && guidedTTY(os.Stdout) {
			return guidedSetup(nil)
		}
		return commandError("choose a command")
	}
	if args[0] == "setup" {
		return guidedSetup(args[1:])
	}
	action := args[0]
	args = args[1:]
	if action == "version" {
		// The number is the same for every development build. The hash is the
		// one in RAW_SHA256SUMS and tells them apart.
		self, err := os.Executable()
		if err != nil {
			return err
		}
		body, err := os.ReadFile(self)
		if err != nil {
			return err
		}
		sum := fmt.Sprintf("%x", sha256.Sum256(body))
		if guidedTTY(os.Stdout) && (len(args) == 0 || args[0] != "--json") {
			fmt.Printf("Volumi Server %s\nSHA-256 %s\n", version, sum)
			return nil
		}
		return output(map[string]string{"version": version, "sha256": sum})
	}
	if action == "help" || action == "--help" || action == "-h" {
		fmt.Print(helpText)
		if len(args) > 0 && args[0] == "all" {
			fmt.Println("\nAll options\n" + usage)
		}
		return nil
	}
	if action == "pair" && len(args) > 0 {
		action += " " + args[0]
		args = args[1:]
	}
	device := ""
	if action == "pair revoke" && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		device = args[0]
		args = args[1:]
	}
	switch action {
	case "init", "serve", "status", "doctor", "backup", "restore", "pair short", "pair create", "pair revoke":
	case "pair":
		return commandError("choose pair short, pair create or pair revoke")
	default:
		return commandError("unknown command %q", action)
	}
	flags := flag.NewFlagSet("volumi", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	asJSON := flags.Bool("json", false, "status and doctor print JSON in a terminal")
	dir := flags.String("data-dir", "", "private data directory")
	to := flags.String("to", "", "backup only, new folder for the copy")
	verify := flags.String("verify-stable", "", "offline doctor only, exact revision")
	journal := flags.Bool("test-journal", false, "incremental synthetic store, fresh root only")
	pages := flags.Bool("test-receipt-pages", false, "experimental synthetic format for new roots only")
	index := flags.Bool("test-receipt-index", false, "experimental synthetic format without a change limit, fresh root only")
	quota := flags.String("quota", "", "bytes, KiB, MiB or GiB")
	listen := flags.String("listen", "127.0.0.1:9443", "numeric loopback address, or private address with TLS")
	cert := flags.String("tls-cert", "", "existing TLS certificate chain")
	key := flags.String("tls-key", "", "existing TLS private key")
	parentPID := flags.Int("parent-pid", 0, "exit when the specified direct parent exits")
	ephemeral := flags.Bool("test-tailnet-tls", false, "temporary pinned private TLS listener")
	peer := flags.String("test-peer", "", "permitted 100.64/10 client IP for temporary listener")
	identity := flags.String("test-identity", "", "explicit private pilot name on TLS port 47831")
	owner := flags.Bool("test-stdin-owner", false, "shut down on stdin EOF")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print(helpText)
			return nil
		}
		return commandError("%w", err)
	}
	session, err := newTestSession(action, *listen, *cert, *key, *peer, *ephemeral, *owner)
	if err != nil {
		return err
	}
	if *identity != "" {
		if err := session.setIdentity(*identity, *listen); err != nil {
			return err
		}
	}
	if *journal && (*pages || action != "init") {
		return errors.New("test-journal requires fresh init without paging")
	}
	if *index && (*pages || *journal || action != "init") {
		return errors.New("test-receipt-index requires fresh init without another format")
	}
	if *pages && action != "init" {
		return errors.New("test-receipt-pages requires fresh init")
	}
	if *verify != "" && action != "doctor" {
		return errors.New("verify-stable requires offline doctor")
	}
	if *to != "" && action != "backup" {
		return commandError("--to belongs to backup")
	}
	if *parentPID != 0 && (action != "serve" || *parentPID <= 1 || *parentPID != os.Getppid()) {
		return errors.New("--parent-pid requires serve and the current direct parent PID")
	}
	if action == "pair revoke" && device == "" && flags.NArg() == 1 {
		device = flags.Arg(0)
	} else if flags.NArg() != 0 {
		return commandError("unexpected argument %q", flags.Arg(0))
	}
	if *dir == "" {
		return commandError("add --data-dir and the folder of your drive")
	}
	root, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(root))
	if err != nil {
		return explain(err, root)
	}
	// Darwin exposes /var and /tmp as system aliases. Never resolve a supplied fixture symlink.
	if parent != filepath.Dir(root) && !(runtime.GOOS == "darwin" && parent == "/private"+filepath.Dir(root) &&
		(strings.HasPrefix(root, "/var/") || strings.HasPrefix(root, "/tmp/"))) {
		return errUnsafe
	}
	root = filepath.Join(parent, filepath.Base(root))
	if root == "/" {
		return errUnsafe
	}
	if action == "init" {
		var n int64
		if *quota != "" {
			n, err = quotaBytes(*quota)
			if err != nil {
				return err
			}
		}
		var create func(string, int64) (*drive.Store, error)
		switch {
		case *pages:
			create = drive.CreatePaged
		case *journal:
			create = drive.CreateJournal
		case *index:
			create = drive.CreateIndexed
		}
		if err := initializeFormat(root, n, create); err != nil {
			return err
		}
	}
	if action == "restore" {
		return explain(restoreDrive(root), root)
	}
	c, err := readConfig(root)
	if err != nil {
		return explain(err, root)
	}
	if err := directory(filepath.Join(root, "store")); err != nil {
		return err
	}
	for _, name := range []string{"auth.lock", "owner.lock"} {
		f, err := privateFile(filepath.Join(root, name), os.O_RDWR)
		if err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	switch action {
	case "init":
		return output(map[string]any{"version": version, "workspace": c.Workspace, "quota": c.Quota})
	case "pair short":
		if !guidedTTY(os.Stdin) || !guidedTTY(os.Stdout) {
			return errors.New("short pairing requires a direct terminal for input and output")
		}
		return guidedPair(root, c, os.Stdout, guidedNetwork)
	case "pair create":
		code, err := createCode(root)
		if err != nil {
			return err
		}
		return output(map[string]any{"code": code, "workspace": c.Workspace, "expiresIn": 300})
	case "pair revoke":
		if err := revoke(root, device); err != nil {
			return err
		}
		return output(map[string]bool{"revoked": true})
	case "serve", "status", "doctor", "backup":
		if action == "backup" {
			if *to, err = newCopyRoot(*to); err != nil {
				return err
			}
		}
		owner, err := lock(root, "owner.lock", syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EWOULDBLOCK) && action != "serve" && action != "backup" && *verify == "" {
			var live runtimeInfo
			if err := readJSON(root, "running.json", &live); err != nil {
				return err
			}
			if live.PID <= 0 || syscall.Kill(live.PID, 0) != nil || live.Workspace != c.Workspace {
				return errors.New("busy, state unavailable")
			}
			return status(root, c, live, *asJSON)
		}
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return errors.New("this drive is already in use by a running server. Stop that server first")
		}
		if err != nil {
			return err
		}
		defer owner.Close()
		store, err := drive.OpenExisting(filepath.Join(root, "store"), c.Quota)
		if err != nil {
			return err
		}
		defer store.Close()
		if *verify != "" {
			rev, err := strconv.ParseUint(*verify, 10, 64)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := store.VerifyStable(ctx, rev); err != nil {
				return err
			}
			return output(map[string]any{"revision": rev, "stable": true})
		}
		if action == "backup" {
			return backup(c, store, *to)
		}
		if action == "serve" {
			return serve(root, c, store, *listen, *cert, *key, *parentPID, session)
		}
		return status(root, c, runtimeInfo{Status: store.Status(), Workspace: c.Workspace}, *asJSON)
	}
	return nil
}

type runtimeInfo struct {
	drive.Status
	Private   *guidedIdentity `json:"private,omitempty"`
	Workspace string          `json:"workspace"`
	Endpoint  string          `json:"endpoint"`
	PID       int             `json:"pid"`
}

func status(root string, c config, live runtimeInfo, asJSON bool) error {
	free, err := diskFree(root)
	if err != nil {
		return err
	}
	devices := make([]string, 0, len(c.Devices))
	for id := range c.Devices {
		devices = append(devices, id)
	}
	sort.Strings(devices)
	check := "store reopened"
	if live.PID != 0 {
		check = "running snapshot only"
	}
	return showReport(report{version, c.Workspace, live.PID != 0, live.Endpoint, live.Revision, live.Quota, live.Used,
		free, devices, check}, root, asJSON)
}

type gateway struct {
	root          string
	workspace     string
	handler       http.Handler
	identity      *pilotIdentity
	limitMu       sync.Mutex
	reset         time.Time
	attempts      int
	active        chan struct{}
	watches       chan struct{}
	pairs         chan struct{} // a device without a token must not take the slots of paired ones
	watchRevision func(uint64) <-chan struct{}
	stopping      <-chan struct{}
}

func (g *gateway) allowPair() bool {
	g.limitMu.Lock()
	defer g.limitMu.Unlock()
	if time.Now().After(g.reset) {
		g.reset = time.Now().Add(time.Minute)
		g.attempts = 0
	}
	g.attempts++
	return g.attempts <= 12
}

type response struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *response) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }
func (r *response) Write(b []byte) (int, error) {
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rw := &response{ResponseWriter: w, status: 200}
	defer func() {
		if rw.status >= 400 { // the app polls, and successes would bury the errors
			log.Printf("status=%d bytes=%d duration_us=%d", rw.status, rw.bytes, time.Since(start).Microseconds())
		}
	}()
	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Cache-Control", "no-store")
	slots := g.active
	switch r.URL.Path {
	case "/v1/watch":
		slots = g.watches
	case "/v1/pair":
		slots = g.pairs
	}
	if slots != nil {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			rw.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}
	if r.Header.Get("Origin") != "" {
		rw.WriteHeader(403)
		return
	}
	if g.identity != nil && r.URL.Path == "/v1/identity" {
		g.showIdentity(rw, r)
		return
	}
	if r.URL.Path == "/v1/pair" {
		if r.Method != "POST" {
			rw.WriteHeader(405)
			return
		}
		if !g.allowPair() {
			rw.WriteHeader(429)
			return
		}
		var input struct {
			Code string `json:"code"`
		}
		d := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 1024))
		d.DisallowUnknownFields()
		if d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF || (!validHex(input.Code, 32) && !validShortCode(input.Code)) {
			rw.WriteHeader(400)
			return
		}
		binding := ""
		if validShortCode(input.Code) {
			remote, parseErr := netip.ParseAddrPort(r.RemoteAddr)
			if g.identity == nil || parseErr != nil || remote.Addr().Unmap() != g.identity.peer ||
				r.TLS == nil || !r.TLS.HandshakeComplete || r.TLS.Version != tls.VersionTLS13 {
				rw.WriteHeader(http.StatusForbidden)
				return
			}
			binding = pairingBinding(g.identity.peer.String(), g.identity.leafSHA256)
		}
		result, err := exchangeBound(g.root, input.Code, time.Now, binding)
		if errors.Is(err, errDenied) {
			rw.WriteHeader(401)
			return
		}
		if err != nil {
			rw.WriteHeader(503)
			return
		}
		json.NewEncoder(rw).Encode(result)
		return
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || len(r.Header.Values("Authorization")) != 1 || !validHex(token, 64) ||
		len(r.Header.Values("X-Volumi-Workspace")) != 1 || r.Header.Get("X-Volumi-Workspace") != g.workspace {
		rw.WriteHeader(401)
		return
	}
	if r.URL.Path == "/v1/hold" || r.URL.Path == "/v1/release" {
		g.changeHold(rw, r, token)
		return
	}
	if r.URL.Path == "/v1/remove" {
		g.removeDrive(rw, r, token)
		return
	}
	l := g.authorize(rw, r, token)
	if l == nil {
		return
	}
	if r.URL.Path == "/v1/watch" {
		// Let revocation proceed during the wait. Reauthenticate under
		// the shared lock before reading or returning any status.
		l.Close()
		if !g.waitForRevision(rw, r) {
			return
		}
		l = g.authorize(rw, r, token)
		if l == nil {
			return
		}
		r = r.Clone(r.Context())
		r.URL = &url.URL{Path: "/v1/status"}
	}
	defer l.Close()
	g.handler.ServeHTTP(rw, r)
}

func (g *gateway) waitForRevision(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return false
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["revision"]) != 1 || len(query["timeoutMs"]) > 1 {
		w.WriteHeader(http.StatusBadRequest)
		return false
	}
	revision, err := strconv.ParseUint(query.Get("revision"), 10, 64)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return false
	}
	ms := 10000
	if query.Has("timeoutMs") {
		ms, err = strconv.Atoi(query.Get("timeoutMs"))
		if err != nil || ms < 1 || ms > 20000 {
			w.WriteHeader(http.StatusBadRequest)
			return false
		}
	}
	if g.watchRevision == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return false
	}
	if changed := g.watchRevision(revision); changed != nil {
		timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-changed:
		case <-timer.C:
		case <-r.Context().Done():
			w.WriteHeader(http.StatusServiceUnavailable)
			return false
		case <-g.stopping:
			w.WriteHeader(http.StatusServiceUnavailable)
			return false
		}
	}
	return true
}

// Caller must hold the returned shared lock until the response is sent.
func (g *gateway) authorize(rw http.ResponseWriter, r *http.Request, token string) *os.File {
	var c config
	l := g.authenticate(rw, r, token, syscall.LOCK_SH, &c)
	if l == nil {
		return nil
	}
	if !c.admits(r, token) {
		l.Close()
		refuse(rw, r, http.StatusConflict, "EHELD")
		return nil
	}
	return l
}

// refuse names the cause for a change. The caller can then settle it as never
// committed. Older apps recognize a bare status on reads.
func refuse(w http.ResponseWriter, r *http.Request, status int, code string) {
	w.WriteHeader(status)
	if r.Method == http.MethodPost {
		json.NewEncoder(w).Encode(map[string]string{"error": code})
	}
}

func (g *gateway) authenticate(rw http.ResponseWriter, r *http.Request, token string, mode int, c *config) *os.File {
	l, err := lock(g.root, "auth.lock", mode)
	if err != nil {
		rw.WriteHeader(503)
		return nil
	}
	*c, err = loadConfig(g.root)
	if err != nil || c.Workspace != g.workspace {
		l.Close()
		rw.WriteHeader(503)
		return nil
	}
	for _, digest := range c.Devices {
		if matches(digest, token) {
			if c.Removed != 0 && r.URL.Path != "/v1/remove" {
				l.Close()
				refuse(rw, r, http.StatusGone, "EREMOVED")
				return nil
			}
			return l
		}
	}
	l.Close()
	refuse(rw, r, http.StatusUnauthorized, "EAUTH")
	return nil
}

func allowed(address string, secure bool) bool {
	a, err := netip.ParseAddrPort(address)
	if err != nil || a.Addr().Zone() != "" {
		return false
	}
	ip := a.Addr().Unmap()
	return ip.IsLoopback() || secure && (ip.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip))
}

func watchParent(ctx context.Context, pid int, stop context.CancelFunc) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if os.Getppid() != pid {
			stop()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func serve(root string, c config, s *drive.Store, address, cert, key string, parentPID int, session testSession) error {
	return serveWithReady(root, c, s, address, cert, key, parentPID, session, nil)
}

func serveWithReady(root string, c config, s *drive.Store, address, cert, key string, parentPID int, session testSession, ready func(runtimeInfo, string, time.Time) error) error {
	secure := session.peer.IsValid() || cert != "" && key != ""
	if (cert == "") != (key == "") || !allowed(address, secure) {
		return errors.New("numeric loopback required, or private numeric address with --tls-cert and --tls-key")
	}
	var cfg *tls.Config
	scheme := "http"
	var public string
	if session.serviceTLS != nil {
		if !session.peer.IsValid() || session.identityName == "" || address != netip.AddrPortFrom(session.local, 47831).String() {
			return errUnsafe
		}
		cfg = session.serviceTLS
		scheme = "https"
	} else if session.peer.IsValid() {
		var err error
		cfg, public, err = ephemeralTLS(session.local, time.Now())
		if err != nil {
			return err
		}
		scheme = "https"
	} else if secure {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return errors.New("cannot load TLS identity")
		}
		cfg = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}}
		scheme = "https"
	}
	ln, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer ln.Close()
	if session.peer.IsValid() {
		ln = peerListener{ln, session.peer}
	}
	if secure {
		ln = tls.NewListener(ln, cfg)
	}
	live := runtimeInfo{Status: s.Status(), Workspace: c.Workspace, Endpoint: scheme + "://" + ln.Addr().String(), PID: os.Getpid()}
	g := &gateway{root: root, workspace: c.Workspace, handler: s, active: make(chan struct{}, 8),
		watches: make(chan struct{}, 16), pairs: make(chan struct{}, 2), watchRevision: s.WatchRevision}
	var fingerprint string
	if session.identityName != "" {
		fingerprint = hash(string(cfg.Certificates[0].Certificate[0]))
		g.identity = &pilotIdentity{name: session.identityName, peer: session.peer, leafSHA256: fingerprint}
		leaf, err := x509.ParseCertificate(cfg.Certificates[0].Certificate[0])
		if err != nil {
			return err
		}
		live.Private = &guidedIdentity{session.identityName, session.peer.String(), fingerprint, leaf.NotAfter}
	}
	if err := publish(root, "running.json", live); err != nil {
		return err
	}
	// running.json is an advisory CLI snapshot. Keep the authoritative catalog,
	// receipts, device configuration and GET /status on their original paths.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	srv := http.Server{Handler: g, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Requests that already started may finish during the shutdown below. Only
	// long polls stop at once.
	g.stopping = ctx.Done()
	requests, abort := context.WithCancel(context.Background())
	defer abort()
	srv.BaseContext = func(net.Listener) context.Context { return requests }
	if parentPID != 0 {
		go watchParent(ctx, parentPID, stop)
	}
	if session.stdinOwner {
		go watchOwner(os.Stdin, stop)
	}
	startup := struct {
		runtimeInfo
		Public     string `json:"testCAPEM,omitempty"`
		LeafSHA256 string `json:"leafSHA256,omitempty"`
	}{live, public, fingerprint}
	startup.Private = nil // Keep private pairing context out of the automation protocol.
	if ready != nil {
		if cfg == nil || fingerprint == "" || live.Private == nil {
			return errUnsafe
		}
		if err = ready(live, fingerprint, live.Private.Expiry); err != nil {
			return err
		}
	} else if err := output(startup); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	for {
		select {
		case <-ticker.C:
			if err := refreshSnapshot(root, &live, s.Status()); err != nil {
				log.Print("diagnostic snapshot unavailable")
			}

		case err := <-done:
			return err
		case <-ctx.Done():
			timeout, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return srv.Shutdown(timeout)
		}
	}
}

func refreshSnapshot(root string, live *runtimeInfo, status drive.Status) error {
	if live.Status == status {
		return nil
	}
	candidate := *live
	candidate.Status = status
	if err := publish(root, "running.json", candidate); err != nil {
		return err
	}
	*live = candidate
	return nil
}
