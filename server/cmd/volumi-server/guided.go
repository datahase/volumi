package main

import (
	"bufio"
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unsafe"

	"volumi.local/server/drive"
)

func guidedTTY(file *os.File) bool {
	var size [4]uint16
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&size)))
	return errno == 0
}

type guidedUI struct {
	in      *bufio.Scanner
	out     io.Writer
	color   bool
	network func() (netip.Addr, []guidedPeer, error)
}

func (ui guidedUI) heading() {
	if ui.color {
		// Alpha samples at the center of each 22x14 cell in the approved
		// Volumi-Portal-Symbol.png, packed two rows per terminal character.
		const olive = "\033[38;2;66;71;45m"
		const rust = "\033[38;2;196;102;61m"
		const paper = "\033[48;2;248;247;242m"
		const reset = "\033[0m"
		for _, line := range [][2]string{
			{"          ▄ ", "     ▄▄███"},
			{"          █ ", "▄▄▄███████"},
			{"          █ ", "██████████"},
			{"███████████ ", "████████▀▀"},
			{"███████████ ", "████▀▀    "},
			{"███████████ ", "▀         "},
			{"▀██████████ ", "          "},
		} {
			fmt.Fprintln(ui.out, paper+olive+" "+line[0]+rust+line[1]+" "+reset)
		}
	}
	fmt.Fprintln(ui.out, "Volumi Server  /  Private storage")
	fmt.Fprintln(ui.out, "Keep another copy of every file you put on this drive.")
}

func (ui guidedUI) ask(label string) (string, error) {
	if _, err := fmt.Fprint(ui.out, label); err != nil {
		return "", err
	}
	if !ui.in.Scan() {
		if err := ui.in.Err(); err != nil {
			return "", err
		}
		return "", errors.New("input closed. Setup cancelled")
	}
	return strings.TrimSpace(ui.in.Text()), nil
}

// choose asks again after an answer that cannot be used.
func (ui guidedUI) choose(label string, accept func(string) error) error {
	for {
		value, err := ui.ask(label)
		if err != nil {
			return err
		}
		if err = accept(value); err == nil {
			return nil
		}
		fmt.Fprintf(ui.out, "   Not possible: %v.\n   Try again, or press Control-C to cancel.\n", err)
	}
}

func guidedName(name string) error {
	if !pilotName.MatchString(name) {
		return errors.New("use 1–63 letters or digits, with spaces, hyphens, underscores or dots inside")
	}
	return nil
}

func guidedQuota(value, root string) (int64, error) {
	value = strings.ReplaceAll(value, " ", "")
	if _, err := strconv.Atoi(value); err == nil {
		value += "GiB"
	}
	n, err := quotaBytes(value)
	if err != nil {
		return 0, errors.New("enter a size such as 50GiB")
	}
	if n < 1<<30 {
		return 0, errors.New("use at least 1GiB")
	}
	free, err := diskFree(filepath.Dir(root))
	if err != nil {
		return 0, err
	}
	if uint64(n) > free {
		return 0, fmt.Errorf("only %s is free on that disk", humanBytes(free))
	}
	return n, nil
}

func guidedRoot(root string) error {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" || strings.IndexFunc(root, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return errors.New("choose an absolute path for a new folder")
	}
	parent := filepath.Dir(root)
	real, err := filepath.EvalSymlinks(parent)
	if err != nil || real != parent {
		return errors.New("use an existing parent folder without symbolic links")
	}
	info, err := os.Lstat(parent)
	if err != nil || !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) || info.Mode().Perm()&0722 != 0700 {
		return errors.New("choose a writable parent you own that other users cannot write")
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		return errors.New("choose a new folder. Existing or inaccessible paths are never reused")
	}
	return nil
}

type guidedPlan struct {
	root, name string
	local      netip.Addr
	peer       guidedPeer
	quota      int64
}

func (p guidedPlan) address() string { return netip.AddrPortFrom(p.local, 47831).String() }

func (p guidedPlan) session() (testSession, error) {
	s, err := newTestSession("serve", p.address(), "", "", p.peer.IP.String(), true, false)
	if err != nil {
		return s, err
	}
	err = s.setIdentity(p.name, p.address())
	return s, err
}

func guidedQuote(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\"'\"'") + "'" }

// self is how the owner can start this same program again: the short name when
// the shell finds this program under it, else the full path.
func self() string {
	exe, err := os.Executable()
	if err != nil {
		return "volumi"
	}
	for _, name := range names {
		if found, err := exec.LookPath(name); err == nil && filepath.IsAbs(found) && leadsTo(found, exe) {
			return name
		}
	}
	return guidedQuote(programs(exe)[0])
}

// names of the program and of its Homebrew package. The second one is from
// preview.1. Scripts and installed services still use it.
var names = []string{"volumi", "volumi-server"}

func leadsTo(link, exe string) bool {
	real, err := filepath.EvalSymlinks(link)
	want, wantErr := filepath.EvalSymlinks(exe)
	return err == nil && wantErr == nil && real == want
}

// programs lists the paths of this program that also work after an update, the
// best one first. Linux reports Homebrew's folder of one version, which an
// upgrade deletes. The links in opt move on.
func programs(exe string) (paths []string) {
	if prefix, _, ok := strings.Cut(exe, "/Cellar/volumi"); ok {
		for _, formula := range names {
			for _, name := range names {
				if stable := filepath.Join(prefix, "opt", formula, "bin", name); leadsTo(stable, exe) {
					paths = append(paths, stable)
				}
			}
		}
	}
	return append(paths, exe)
}

func (p guidedPlan) serviceHint(w io.Writer) {
	fmt.Fprintln(w, "\nBackground service (optional)\n No service has been installed or started.")
	fmt.Fprint(w, "Add --dry-run to check the installation first.\nRun each command separately to install and start the service.\n\n")
	fmt.Fprintf(w, "%[1]s service install --data-dir %[2]s --listen %[3]s --peer %[4]s --name %[5]s\n%[1]s service start\n",
		self(), guidedQuote(p.root), p.address(), p.peer.IP, guidedQuote(p.name))
	fmt.Fprintf(w, "\nOnce started, pair your Mac:\n\n%s pair short --data-dir %s\n", self(), guidedQuote(p.root))
}

func guidedSetup(args []string) error {
	tty := guidedTTY(os.Stdin) && guidedTTY(os.Stdout)
	_, noColor := os.LookupEnv("NO_COLOR")
	color := tty && !noColor && os.Getenv("TERM") != "" && os.Getenv("TERM") != "dumb"
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 4096)
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	return (guidedUI{in, os.Stdout, color, guidedNetwork}).run(args, tty, home)
}

func (ui guidedUI) run(args []string, tty bool, home string) error {
	flags := flag.NewFlagSet("volumi setup", flag.ContinueOnError)
	flags.SetOutput(ui.out)
	dry := flags.Bool("dry-run", false, "preview only, without creating storage, pairing or listening")
	var p guidedPlan
	flags.StringVar(&p.root, "data-dir", "", "absolute path to a new private directory")
	flags.StringVar(&p.name, "name", "", "drive name")
	limit := flags.String("limit", "", "storage limit, such as 50GiB")
	selection := flags.String("peer", "", "online Mac Tailscale IPv4 address")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected setup arguments")
	}
	if !*dry && !tty {
		return errors.New("setup requires an interactive terminal for input and output. Use setup --dry-run to preview")
	}
	if !*dry && (os.Getuid() == 0 || os.Getuid() != os.Geteuid()) {
		return errors.New("run setup as a regular user without sudo")
	}
	ui.heading()
	if *dry {
		fmt.Fprintln(ui.out, "Preview only. No directory, pairing code, listener or service will be created.")
	}
	local, peers, err := ui.network()
	if err != nil {
		return err
	}
	p.local = local
	if len(peers) == 0 {
		return errors.New("no online Mac found. Connect the Mac to the same Tailscale network")
	}
	if *selection == "" && tty {
		fmt.Fprintln(ui.out, "\n1  Choose the Mac that can connect")
		for i, peer := range peers {
			fmt.Fprintf(ui.out, "   %d. %s  (%s)\n", i+1, peer.Name, peer.IP)
		}
		if err := ui.choose("Mac number: ", func(value string) error {
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > len(peers) {
				return fmt.Errorf("enter a number from 1 to %d", len(peers))
			}
			p.peer = peers[n-1]
			return nil
		}); err != nil {
			return err
		}
	} else if *selection != "" {
		for _, peer := range peers {
			if peer.IP.String() == *selection {
				p.peer = peer
				break
			}
		}
		if !p.peer.IP.IsValid() {
			return errors.New("selected address is not an online Mac on this Tailscale network")
		}
	}
	if p.name == "" && tty {
		if err := ui.choose("\n2  Drive name [My Drive]: ", func(value string) error {
			p.name = cmp.Or(value, "My Drive")
			return guidedName(p.name)
		}); err != nil {
			return err
		}
	}
	p.name = cmp.Or(p.name, "My Drive")
	if err := guidedName(p.name); err != nil {
		return err
	}
	defaultRoot := filepath.Join(home, "Volumi")
	for i := 2; i < 100; i++ {
		if _, err := os.Lstat(defaultRoot); err != nil {
			break
		}
		defaultRoot = filepath.Join(home, fmt.Sprintf("Volumi-%d", i))
	}
	if p.root == "" && tty {
		if err := ui.choose(fmt.Sprintf("\n3  New storage folder [%q]: ", defaultRoot), func(value string) error {
			p.root = cmp.Or(value, defaultRoot)
			return guidedRoot(p.root)
		}); err != nil {
			return err
		}
	}
	p.root = cmp.Or(p.root, defaultRoot)
	if err := guidedRoot(p.root); err != nil {
		return err
	}
	setQuota := func(value string) error {
		p.quota, err = guidedQuota(cmp.Or(value, "5GiB"), p.root)
		return err
	}
	if *limit == "" && tty {
		free, err := diskFree(filepath.Dir(p.root))
		if err != nil {
			return err
		}
		if err := ui.choose(fmt.Sprintf("\n4  Storage limit in GiB, %s free [5]: ", humanBytes(free)), setQuota); err != nil {
			return err
		}
	} else if err := setQuota(*limit); err != nil {
		return err
	}
	fmt.Fprintf(ui.out, "\n%s  /  %s limit\nNew folder: %q\nPrivate HTTPS: https://%s\n", p.name, humanBytes(uint64(p.quota)), p.root, p.address())
	if !p.peer.IP.IsValid() {
		fmt.Fprintf(ui.out, "%d online Mac(s). Choose one in the wizard or preview with --peer IP.\n", len(peers))
		return nil // Unselected previews are permitted only outside an interactive terminal.
	}
	session, err := p.session()
	if err != nil {
		return err
	}
	fmt.Fprintf(ui.out, "Allowed Mac: %s (%s)\n", p.peer.Name, p.peer.IP)
	if *dry {
		return nil
	}
	fmt.Fprint(ui.out, "\n5  Choose how to start\n\n   1. Create the drive and run in this terminal\n   2. Create the drive only. Show how to run it in the background.\n\n")
	choice, err := ui.ask("Select 1 or 2, or press Return to cancel: ")
	if err != nil {
		return err
	}
	if choice != "1" && choice != "2" {
		fmt.Fprintln(ui.out, "Cancelled. No changes made.")
		return nil
	}
	confirm, err := ui.ask("\nType CREATE to confirm this new folder: ")
	if err != nil {
		return err
	}
	if confirm != "CREATE" {
		fmt.Fprintln(ui.out, "Cancelled. No changes made.")
		return nil
	}
	current, active, err := ui.network()
	if err != nil {
		return err
	}
	valid := false
	for _, peer := range active {
		if peer == p.peer {
			valid = true
		}
	}
	if current != p.local || !valid {
		return errors.New("Tailscale devices changed. Restart setup")
	}
	if err := guidedRoot(p.root); err != nil {
		return err
	}
	// Journal mode always requires an exclusive mkdir, even across a race.
	if err := initializeFormat(p.root, p.quota, drive.CreateJournal); err != nil {
		return fmt.Errorf("could not initialize storage. Keep any partial folder for inspection: %w", err)
	}
	fmt.Fprintf(ui.out, "Created %q. Check it at any time with:\n%s status --data-dir %s\n", p.root, self(), guidedQuote(p.root))
	if choice == "2" {
		if err := checkParents(home, false, true, nil); err != nil {
			fmt.Fprintf(ui.out, "\nBefore installing the background service:\n%v\n", err)
		}
		p.serviceHint(ui.out)
		return nil
	}
	return p.foreground(ui.out, session)
}

func (p guidedPlan) foreground(w io.Writer, session testSession) error {
	owner, err := lock(p.root, "owner.lock", syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return err
	}
	defer owner.Close()
	c, err := readConfig(p.root)
	if err != nil {
		return err
	}
	store, err := drive.OpenExisting(filepath.Join(p.root, "store"), c.Quota)
	if err != nil {
		return err
	}
	defer store.Close()
	return serveWithReady(p.root, c, store, p.address(), "", "", 0, session,
		func(live runtimeInfo, fingerprint string, expiry time.Time) error {
			return p.announce(w, live, fingerprint, expiry)
		})
}

func (p guidedPlan) announce(w io.Writer, live runtimeInfo, fingerprint string, expiry time.Time) error {
	if strings.IndexFunc(p.root, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return errors.New("cannot display an unsafe storage path")
	}
	if live.Private == nil || *live.Private != (guidedIdentity{p.name, p.peer.IP.String(), fingerprint, expiry}) || live.Endpoint != "https://"+p.address() || !validHex(fingerprint, 64) || !expiry.After(time.Now()) {
		return errors.New("could not verify private server identity")
	}
	code, err := issueBoundShort(p.root, time.Now, pairingBinding(p.peer.IP.String(), fingerprint))
	if err != nil {
		return err
	}
	cfg, err := readConfig(p.root)
	if err != nil || !shortActive(cfg) {
		return errors.New("could not verify pairing state")
	}
	_, err = fmt.Fprintf(w, "\nListening  /  %s\nStorage: %s of %s used\nFingerprint (leafSHA256):\n%s\nCertificate expires %s. Check the fingerprint again on reconnect.\n\nOn the Mac, open Volumi > Add Storage. Check the Linux computer and choose %s.\nCompare all 64 fingerprint characters before entering the private code. Stop on any mismatch.\nOne-time code: %s\nExpires %s (two minutes). Keep it private.\nFor a replacement in another terminal: %s pair short --data-dir %s\nDisconnect the drive on the Mac before stopping the server. In foreground mode press Control-C to stop.\n",
		live.Endpoint, humanBytes(uint64(live.Used)), humanBytes(uint64(live.Quota)), fingerprint, expiry.Format(time.RFC3339), p.name, code, time.Unix(cfg.Expires, 0).Format(time.RFC3339), self(), guidedQuote(p.root))
	return err
}

// Present only in the private runtime snapshot of an identity-enabled listener.
// The gateway enforces the actual TLS and peer checks independently on exchange.
type guidedIdentity struct {
	Name        string    `json:"name"`
	Peer        string    `json:"peer"`
	Fingerprint string    `json:"fingerprint"`
	Expiry      time.Time `json:"expiry"`
}

func guidedLive(root string, c config) (runtimeInfo, error) {
	var live runtimeInfo
	owner, err := lock(root, "owner.lock", syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		owner.Close()
		return live, errors.New("start your private Volumi server first")
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) || readJSON(root, "running.json", &live) != nil ||
		live.Workspace != c.Workspace || live.Private == nil || live.PID <= 0 || syscall.Kill(live.PID, 0) != nil {
		return runtimeInfo{}, errors.New("cannot verify a running peer-locked server")
	}
	return live, nil
}

func guidedPair(root string, c config, w io.Writer, network func() (netip.Addr, []guidedPeer, error)) error {
	live, err := guidedLive(root, c)
	if err != nil {
		return err
	}
	local, peers, err := network()
	if err != nil {
		return err
	}
	p := guidedPlan{root: root, name: live.Private.Name, local: local}
	for _, peer := range peers {
		if peer.IP.String() == live.Private.Peer {
			p.peer = peer
		}
	}
	if !p.peer.IP.IsValid() {
		return errors.New("the allowed Mac must be online on Tailscale")
	}
	if _, err := p.session(); err != nil {
		return err
	}
	var msg strings.Builder
	if err := p.announce(&msg, live, live.Private.Fingerprint, live.Private.Expiry); err != nil {
		return err
	}
	current, err := guidedLive(root, c)
	if err != nil || live.Endpoint != current.Endpoint || live.PID != current.PID || *live.Private != *current.Private {
		return errors.New("private server changed during pairing. Verify status and request a new code")
	}
	_, err = io.WriteString(w, msg.String())
	return err
}
