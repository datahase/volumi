package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"volumi.local/server/drive"
)

const unitName = "volumi-server.service"
const serviceUsage = "service install --data-dir DIR --listen TAILSCALE_IP:47831 --peer MAC_IP --name NAME [--dry-run] | start | stop | status | logs | enable | disable | renew | rollback"

type serviceSpec struct{ Root, Workspace, Listen, Peer, Name string }
type serviceFiles struct{ Home, Binary string }
type serviceRecord struct {
	Spec                 serviceSpec
	Certificate, Private []byte
}

func (f serviceFiles) dir() string { return filepath.Join(f.Home, ".config", "volumi-server") }
func (f serviceFiles) unit() string {
	return filepath.Join(f.Home, ".config", "systemd", "user", unitName)
}
func (f serviceFiles) render() ([]byte, error) {
	if !regexp.MustCompile(`^/[a-zA-Z0-9_./+-]+$`).MatchString(f.Binary) || filepath.Clean(f.Binary) != f.Binary {
		return nil, errors.New("use a stable executable path without spaces or shell characters")
	}
	return []byte(`[Unit]
Description=Volumi private storage
After=network-online.target
StartLimitIntervalSec=0

[Service]
Type=exec
ExecStart=` + f.Binary + ` service run
UMask=0077
NoNewPrivileges=yes
LimitCORE=0
LockPersonality=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
SystemCallArchitectures=native
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK
Restart=on-failure
RestartSec=30s
TimeoutStopSec=30s
KillSignal=SIGTERM
StandardInput=null
StandardOutput=null
StandardError=journal

[Install]
WantedBy=default.target
`), nil
}
func (s serviceSpec) session() (testSession, error) {
	t, e := newTestSession("serve", s.Listen, "", "", s.Peer, true, false)
	if e != nil {
		return t, e
	}
	if e = t.setIdentity(s.Name, s.Listen); e != nil {
		return t, e
	}
	if t.local.String() == "100.100.100.100" || t.peer.String() == "100.100.100.100" {
		return t, errUnsafe
	}
	return t, nil
}

// network checks the saved addresses. The Mac must be online only while a
// person installs. A server that starts at boot must not wait for it.
func (s serviceSpec) network(find func() (netip.Addr, []guidedPeer, error), installing bool) error {
	t, e := s.session()
	if e != nil {
		return e
	}
	ip, peers, e := find()
	if e != nil {
		return e
	}
	if ip == t.local {
		if !installing {
			return nil
		}
		for _, p := range peers {
			if p.IP == t.peer {
				return nil
			}
		}
	}
	return errors.New("connect both devices to Tailscale and check the saved addresses")
}
func (s serviceSpec) store() (config, error) {
	var c config
	real, e := filepath.EvalSymlinks(s.Root)
	if e != nil || real != s.Root || !filepath.IsAbs(real) || directory(real) != nil || directory(filepath.Join(real, "store")) != nil {
		return c, errors.New("use an existing, private Volumi data directory without links")
	}
	c, e = readConfig(real)
	if e == nil && s.Workspace != "" && c.Workspace != s.Workspace {
		return c, errUnsafe
	}
	if errors.Is(e, errRemoved) {
		e = explain(e, real)
	}
	return c, e
}
func buildRecord(s serviceSpec) (serviceRecord, error) {
	var r serviceRecord
	t, e := s.session()
	if e != nil {
		return r, e
	}
	cfg, _, e := privateTLS(t.local, time.Now(), 365*24*time.Hour)
	if e != nil {
		return r, e
	}
	key, e := x509.MarshalPKCS8PrivateKey(cfg.Certificates[0].PrivateKey)
	if e != nil {
		return r, e
	}
	return serviceRecord{s, cfg.Certificates[0].Certificate[0], key}, nil
}
func (r serviceRecord) tlsSession() (testSession, time.Time, error) {
	t, e := r.Spec.session()
	if e != nil {
		return t, time.Time{}, e
	}
	leaf, e := x509.ParseCertificate(r.Certificate)
	if e != nil || leaf.VerifyHostname(t.local.String()) != nil || time.Now().Before(leaf.NotBefore) || !time.Now().Before(leaf.NotAfter) {
		return t, time.Time{}, errors.New("invalid or expired server certificate. Verify the original identity before recovery")
	}
	pair, e := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: r.Certificate}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: r.Private}))
	if e != nil {
		return t, time.Time{}, errUnsafe
	}
	t.serviceTLS = &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, SessionTicketsDisabled: true}
	return t, leaf.NotAfter, nil
}

// describe must also work when the certificate is what stopped the service.
func (r serviceRecord) describe(now time.Time) string {
	expires := "unknown, the certificate cannot be read"
	if leaf, e := x509.ParseCertificate(r.Certificate); e == nil {
		expires = leaf.NotAfter.UTC().Format(time.RFC3339)
		if !now.Before(leaf.NotAfter) {
			expires += " (expired, stop the service and run service renew)"
		}
	}
	return fmt.Sprintf("%s  %s\nSHA-256 %s\nExpires %s\n", r.Spec.Name, r.Spec.Listen, hash(string(r.Certificate)), expires)
}
func secureParents(home string, create bool) error {
	return checkParents(home, create, false, nil)
}

// Preflight allows missing directories. Only interactive installation may
// offer to tighten an existing systemd folder, one open descriptor at a time.
func checkParents(home string, create, preview bool, approve func(string) bool) error {

	if !filepath.IsAbs(home) || home == "/" || filepath.Clean(home) != home {
		return errUnsafe
	}
	for _, d := range []string{home, filepath.Join(home, ".config"), filepath.Join(home, ".config", "systemd"), filepath.Join(home, ".config", "systemd", "user"), filepath.Join(home, ".config", "volumi-server")} {
		if create && d != home {
			if e := os.Mkdir(d, 0700); e == nil {
				if e = syncDir(filepath.Dir(d)); e != nil {
					return e
				}
			} else if !errors.Is(e, os.ErrExist) {
				return e
			}
		}
		i, e := os.Lstat(d)
		if preview && d != home && errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return fmt.Errorf("check service folder %q: %w", d, e)
		}
		if !i.IsDir() || i.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			return fmt.Errorf("%q must be a directory owned by you, without symbolic links", d)
		}
		mode := i.Mode().Perm()
		if d == filepath.Join(home, ".config", "volumi-server") && mode != 0700 {
			return fmt.Errorf("private service folder %q has mode %04o. Check its contents and restrict access to 0700", d, mode)
		}
		if mode&0022 == 0 {
			continue
		}
		system := filepath.Join(home, ".config", "systemd")
		eligible := (d == system || d == filepath.Join(system, "user")) && i.Mode() == os.ModeDir|0775
		if eligible && approve != nil && approve(d) {
			fd, err := syscall.Open(d, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
			if err != nil {
				return err
			}
			file := os.NewFile(uintptr(fd), d)
			current, err := file.Stat()
			if err != nil || !os.SameFile(i, current) || current.Mode() != i.Mode() || current.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
				file.Close()
				return fmt.Errorf("folder changed during approval: %q. Retry installation", d)
			}
			err = file.Chmod(0755)
			file.Close()
			if err != nil {
				return err
			}
			continue
		}
		hint := ""
		if eligible {
			hint = " Run service install interactively to review this change."
		}
		return fmt.Errorf("%q has mode %04o. Other users could change your service.%s If this folder is private to you, review its contents and run:\nchmod go-w -- %s", d, mode, hint, guidedQuote(d))
	}
	return nil
}

// Never replace an existing unit, identity, or configuration. An interrupted
// creation leaves a visible partial file that requires explicit inspection.
func createServiceFile(path string, data []byte) error {
	f, e := privateFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY)
	if e != nil {
		return e
	}
	_, e = f.Write(data)
	if e = errors.Join(e, f.Sync(), f.Close()); e != nil {
		return e
	}
	return syncDir(filepath.Dir(path))
}
func (f serviceFiles) verifyUnit(body []byte) error {
	file, e := privateFile(f.unit(), os.O_RDONLY)
	if e != nil {
		return e
	}
	defer file.Close()
	b, e := io.ReadAll(io.LimitReader(file, int64(len(body)+1)))
	if e != nil || !bytes.Equal(body, b) {
		return errors.New("existing service unit differs. No changes made")
	}
	return nil
}

// adopt keeps the path of an installed unit when it is another name of this
// same program, so a service from before the rename to volumi goes on.
func (f serviceFiles) adopt(paths []string) serviceFiles {
	for _, path := range paths {
		f.Binary = path
		if body, e := f.render(); e == nil && f.verifyUnit(body) == nil {
			return f
		}
	}
	f.Binary = paths[0]
	return f
}
func (f serviceFiles) install(s serviceSpec) error {
	body, e := f.render()
	if e != nil {
		return e
	}
	if _, e = s.session(); e != nil {
		return e
	}
	c, e := s.store()
	if e != nil {
		return e
	}
	s.Workspace = c.Workspace
	if e = secureParents(f.Home, true); e != nil {
		return e
	}
	if e = f.verifyUnit(body); e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	var r serviceRecord
	e = readJSON(f.dir(), "private.json", &r)
	if errors.Is(e, os.ErrNotExist) {
		if _, statErr := os.Lstat(f.unit()); !errors.Is(statErr, os.ErrNotExist) {
			return errUnsafe
		}
		r, e = buildRecord(s)
		if e != nil {
			return e
		}
		b, e := json.Marshal(r)
		if e != nil {
			return e
		}
		if e = createServiceFile(filepath.Join(f.dir(), "private.json"), b); e != nil {
			return e
		}
	} else if e != nil {
		return e
	}
	if r.Spec != s {
		return errors.New("a different drive is already configured. No files were replaced")
	}
	if _, _, e = r.tlsSession(); e != nil {
		return e
	}
	if e = f.verifyUnit(body); errors.Is(e, os.ErrNotExist) {
		return createServiceFile(f.unit(), body)
	}
	return e
}
func (f serviceFiles) load() (serviceRecord, error) {
	var r serviceRecord
	if e := secureParents(f.Home, false); e != nil {
		return r, e
	}
	b, e := f.render()
	if e != nil {
		return r, e
	}
	if e = f.verifyUnit(b); e != nil {
		return r, e
	}
	if e = readJSON(f.dir(), "private.json", &r); e != nil {
		return r, e
	}
	if !validHex(r.Spec.Workspace, 32) {
		return r, errUnsafe
	}
	return r, nil
}

const previousIdentity = "previous.json"

// stopped holds the store's owner lock, so no server runs during a change.
func (f serviceFiles) stopped() (serviceRecord, func() error, error) {
	r, e := f.load()
	if e != nil {
		return r, nil, e
	}
	if _, e = r.Spec.store(); e != nil {
		return r, nil, e
	}
	owner, e := lock(r.Spec.Root, "owner.lock", syscall.LOCK_EX|syscall.LOCK_NB)
	if e != nil {
		return r, nil, errors.New("stop the server first. No changes made")
	}
	return f.reload(r.Spec, owner)
}

// reload reads the identity again under the owner lock, because a renewal may
// have finished while this process was getting here.
func (f serviceFiles) reload(s serviceSpec, owner *os.File) (serviceRecord, func() error, error) {
	r, e := f.load()
	if e == nil && r.Spec != s {
		e = errUnsafe
	}
	if e != nil {
		owner.Close()
		return r, nil, e
	}
	return r, owner.Close, nil
}

// renew also works after the certificate expired. The old identity is stored
// first, so an interruption leaves a working one in place.
func (f serviceFiles) renew() (serviceRecord, error) {
	old, done, e := f.stopped()
	if e != nil {
		return old, e
	}
	defer done()
	next, e := buildRecord(old.Spec)
	if e != nil {
		return next, e
	}
	if e = publish(f.dir(), previousIdentity, old); e != nil {
		return next, e
	}
	return next, publish(f.dir(), "private.json", next)
}

func (f serviceFiles) rollback() (serviceRecord, error) {
	now, done, e := f.stopped()
	if e != nil {
		return now, e
	}
	defer done()
	var old serviceRecord
	if e = readJSON(f.dir(), previousIdentity, &old); e != nil {
		return old, errors.New("no previous identity. No changes made")
	}
	if old.Spec != now.Spec {
		return old, errors.New("the previous identity belongs to another drive. No changes made")
	}
	if _, _, e = old.tlsSession(); e != nil {
		return old, e
	}
	return old, publish(f.dir(), "private.json", old)
}
func (f serviceFiles) run(r serviceRecord) error {
	c, e := r.Spec.store()
	if errors.Is(e, errRemoved) {
		// systemd restarts a failed service without end. This is a clean stop,
		// also when the certificate or the network has a problem too.
		fmt.Fprintln(os.Stderr, "volumi:", e)
		return nil
	}
	if e != nil {
		return e
	}
	if _, _, e := r.tlsSession(); e != nil {
		return e
	}
	if e := r.Spec.network(guidedNetwork, false); e != nil {
		return e
	}
	owner, e := lock(r.Spec.Root, "owner.lock", syscall.LOCK_EX|syscall.LOCK_NB)
	if e != nil {
		return e
	}
	r, release, e := f.reload(r.Spec, owner)
	if e != nil {
		return e
	}
	defer release()
	t, _, e := r.tlsSession()
	if e != nil {
		return e
	}
	store, e := drive.OpenExisting(filepath.Join(r.Spec.Root, "store"), c.Quota)
	if e != nil {
		return e
	}
	defer store.Close()
	return serveWithReady(r.Spec.Root, c, store, r.Spec.Listen, "", "", 0, t, func(runtimeInfo, string, time.Time) error { return nil })
}
func verifyManagerUnit(f serviceFiles) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, "/usr/bin/systemctl", "--user", "show", "-p", "FragmentPath", "-p", "DropInPaths", unitName).Output()
	if err != nil {
		return errors.New("cannot confirm user service. Check systemd --user and reload the installed unit")
	}
	valid := map[string]bool{"FragmentPath=" + f.unit(): false, "DropInPaths=": false}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if _, ok := valid[line]; !ok {
			return errors.New("refusing a different or overridden service unit")
		}
		valid[line] = true
	}
	for _, v := range valid {
		if !v {
			return errUnsafe
		}
	}
	return nil
}

func serviceManager(tool string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/"+tool, append([]string{"--user", "--no-pager"}, args...)...)
	cmd.Stdin = nil
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
func serviceCommand(args []string) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "help" {
		fmt.Println(serviceUsage)
		return nil
	}
	if runtime.GOOS != "linux" || os.Getuid() == 0 || os.Geteuid() != os.Getuid() {
		return errors.New("use a regular Linux user with a systemd user session")
	}
	home, e := os.UserHomeDir()
	if e != nil {
		return e
	}
	if h, err := filepath.EvalSymlinks(home); err != nil || h != home {
		return errUnsafe
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" && d != filepath.Join(home, ".config") {
		return errors.New("custom XDG_CONFIG_HOME is not supported")
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	f := serviceFiles{home, exe}
	action := args[0]
	if action == "install" {
		flags := flag.NewFlagSet("service install", flag.ContinueOnError)
		var s serviceSpec
		flags.StringVar(&s.Root, "data-dir", "", "initialized folder")
		flags.StringVar(&s.Listen, "listen", "", "Tailscale IPv4:47831")
		flags.StringVar(&s.Peer, "peer", "", "Mac Tailscale IPv4")
		flags.StringVar(&s.Name, "name", "", "server name")
		dry := flags.Bool("dry-run", false, "validate without installing")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || s.Root == "" {
			return errors.New(serviceUsage)
		}
		s.Root, e = filepath.Abs(s.Root)
		if e != nil {
			return e
		}
		if e = s.network(guidedNetwork, true); e != nil {
			return e
		}
		if _, e = s.store(); e != nil {
			return e
		}
		var approve func(string) bool
		if !*dry && guidedTTY(os.Stdin) && guidedTTY(os.Stderr) {
			scanner := bufio.NewScanner(os.Stdin)
			approve = func(d string) bool {
				fmt.Fprintf(os.Stderr, "\n%q allows group writes (0775). Check that you trust its contents.\nRemove group write access on this folder only (0755)? Type YES to allow [no]: ", d)
				return scanner.Scan() && scanner.Text() == "YES"
			}
		}
		if e = checkParents(home, false, true, approve); e != nil {
			return e
		}
		f = f.adopt(programs(exe))
		unit, e := f.render()
		if e != nil {
			return e
		}
		if *dry {
			fmt.Print(string(unit))
			return nil
		}
		if e = f.install(s); e != nil {
			return e
		}
		fmt.Println("User service installed. Start it separately with", self(), "service start. Use service enable for login startup.")
		return serviceManager("systemctl", "daemon-reload")
	}
	if len(args) != 1 {
		return errors.New(serviceUsage)
	}
	if e = secureParents(home, false); e != nil {
		return e
	}
	f = f.adopt(programs(exe))
	r, e := f.load()
	if e != nil {
		return e
	}
	if action != "run" {
		if e := verifyManagerUnit(f); e != nil {
			return e
		}
	}
	switch action {
	case "run":
		return f.run(r)
	case "renew", "rollback":
		change := f.renew
		if action == "rollback" {
			change = f.rollback
		}
		if r, e = change(); e != nil {
			return e
		}
		fmt.Printf("SHA-256 %[1]s\nStart the service with %[2]s service start. Then run %[2]s pair short --data-dir %[3]s and pair the Mac again. It asks you to compare this fingerprint.\n",
			hash(string(r.Certificate)), self(), guidedQuote(r.Spec.Root))
		return nil
	case "logs":
		return serviceManager("journalctl", "-n", "60", "-u", unitName)
	case "status":
		fmt.Print(r.describe(time.Now()))
		if _, e := r.Spec.store(); errors.Is(e, errRemoved) {
			fmt.Println(e)
		}
		return serviceManager("systemctl", "status", unitName)
	case "start", "enable", "disable", "stop":
		// The service would stop at once without a word in this terminal.
		if _, e := r.Spec.store(); action == "start" && errors.Is(e, errRemoved) {
			return e
		}
		return serviceManager("systemctl", action, unitName)
	}
	return errors.New(serviceUsage)
}
