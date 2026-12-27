package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const guidedFixture = `{
 "BackendState":"Running","Self":{"Online":true,"TailscaleIPs":["100.64.0.1","fd00::1"]},
 "Peer":{
 "linux":{"HostName":"Another","Online":true,"OS":"linux","TailscaleIPs":["100.64.0.2"]},
 "a":{"HostName":"Work","Online":true,"OS":"macOS","TailscaleIPs":["100.64.0.4","fd00::3"]},
 "b":{"HostName":"Old","Online":false,"OS":"macOS","TailscaleIPs":["100.64.0.5"]},
 "e":{"HostName":"Expired","Online":true,"Expired":true,"OS":"macOS","TailscaleIPs":["100.64.0.6"]},
 "d":{"HostName":"Bad\u001B[2J","Online":true,"OS":"macOS","TailscaleIPs":["100.64.0.3"]},
 "c":{"HostName":"Public","Online":true,"OS":"macOS","TailscaleIPs":["100.128.0.6"]}
 }
}`

func guidedFake() (netip.Addr, []guidedPeer, error) { return guidedParse([]byte(guidedFixture)) }

func guidedParent(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Model a private home even on hosts with umask 002.
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	return home
}
func TestGuidedInventory(t *testing.T) {
	local, peers, err := guidedFake()
	if err != nil || local.String() != "100.64.0.1" || len(peers) != 2 || peers[0].Name != "Mac" || peers[1].Name != "Work" {
		t.Fatal("invalid peer list", err)
	}
	for _, pair := range [][2]string{{"Running", "Stopped"}, {"100.64.0.1", "0.0.0.0"}, {"100.64.0.1", "192.168.0.1"}, {"100.64.0.4", "100.64.0.1"}, {"100.64.0.4", "100.64.0.3"}, {"100.64.0.1", "100.100.100.100"}} {
		if _, _, err := guidedParse([]byte(strings.Replace(guidedFixture, pair[0], pair[1], 1))); err == nil {
			t.Fatal("unsafe network")
		}
	}
	var out guidedOutput
	if _, err := out.Write(make([]byte, (2<<20)+1)); err == nil {
		t.Fatal("oversized output")
	}
}

func TestGuidedPreviewCancelAndNonTTY(t *testing.T) {
	home := guidedParent(t)
	for _, tc := range []struct {
		flags, input string
		tty, fail    bool
		want         string
	}{
		{"--dry-run", "2\n\n\n\n", true, false, "Allowed Mac: Work (100.64.0.4)"},
		{"--dry-run", "", false, false, "Choose one"},
		{"--dry-run --peer 100.64.0.4 --name Lab", "", false, false, "https://100.64.0.1:47831"},
		{"--dry-run --peer 100.64.0.5", "", false, true, ""},
		{"--dry-run --name !", "", false, true, ""},
		{"--dry-run --data-dir relative", "", false, true, ""},
		{"--dry-run --listen 0.0.0.0:47831", "", false, true, ""},
		{"", "", false, true, ""},
		{"", "x\n", true, true, "enter a number from 1 to 2"},
		{"--dry-run", "x\n9\n2\n!\nLab\nrelative\n\nlots\n0\n999999\n2\n", true, false, "Lab  /  2 GiB limit"},
		{"--dry-run --peer 100.64.0.4 --limit 3GiB", "", false, false, "3 GiB limit"},
		{"--dry-run --limit 1MiB", "", false, true, ""},
		{"", "2\nLab\n\n\n1\nno\n", true, false, "Cancelled"},
		{"", "2\nLab\n\n\n\n", true, false, "Cancelled"},
	} {
		var out bytes.Buffer
		wizard := guidedUI{bufio.NewScanner(strings.NewReader(tc.input)), &out, false, guidedFake}
		err := wizard.run(strings.Fields(tc.flags), tc.tty, home)
		if (err != nil) != tc.fail || !strings.Contains(out.String(), tc.want) || strings.ContainsAny(out.String(), "\x1b") || strings.Contains(out.String(), "One-time code:") {
			t.Fatalf("unexpected setup result %s %v", tc.flags, err)
		}
		files, err := os.ReadDir(home)
		if err != nil || len(files) != 0 {
			t.Fatal("preview changed directory")
		}
	}
	var output bytes.Buffer
	guidedUI{color: true, out: &output}.heading()
	if !strings.Contains(output.String(), "38;2;66;71;45") || !strings.Contains(output.String(), "38;2;196;102;61") {
		t.Fatal("color output")
	}
	dev, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	if guidedTTY(dev) {
		t.Fatal("false tty")
	}
}

func TestGuidedServicePlanAndFreshOnly(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("wizard requires regular user")
	}
	home := guidedParent(t)
	root := filepath.Join(home, "new 'drive'")
	answers := "2\nStorage\n" + root + "\n\n2\nCREATE\n"
	var out bytes.Buffer
	runWizard := func(args ...string) error {
		return (guidedUI{bufio.NewScanner(strings.NewReader(answers)), &out, false, guidedFake}).run(args, true, home)
	}
	if err := runWizard(); err != nil {
		t.Fatal(err)
	}
	c, err := readConfig(root)
	if err != nil || c.Quota != defaultQuota || len(c.Devices) != 0 || c.CodeHash != "" {
		t.Fatal("unexpected initialized state", err)
	}
	if !strings.Contains(out.String(), self()+" service install --data-dir "+guidedQuote(root)+" --listen 100.64.0.1:47831 --peer 100.64.0.4 --name 'Storage'\n"+self()+" service start") || strings.Contains(out.String(), "One-time code:") {
		t.Fatal("bad service instructions")
	}
	if _, err := os.Lstat(filepath.Join(root, "running.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected startup")
	}
	if err := runWizard("--data-dir", root); err == nil {
		t.Fatal("reused existing storage")
	}
	after, err := readConfig(root)
	if err != nil || c.Workspace != after.Workspace {
		t.Fatal("original changed")
	}
	if !strings.Contains(out.String(), "\n"+self()+" status --data-dir "+guidedQuote(root)+"\n") {
		t.Fatal("status hint does not name this program")
	}
	link := filepath.Join(home, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if guidedRoot(link) == nil || guidedRoot(filepath.Join(link, "other")) == nil {
		t.Fatal("accepted link")
	}
}

func TestGuidedRecheckNetwork(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("wizard requires regular user")
	}
	home := guidedParent(t)
	calls := 0
	ui := guidedUI{bufio.NewScanner(strings.NewReader("2\n\n\n\n1\nCREATE\n")), io.Discard, false, func() (netip.Addr, []guidedPeer, error) {
		ip, peers, err := guidedFake()
		calls++
		if calls == 2 {
			peers = peers[:1]
		}
		return ip, peers, err
	}}
	if err := ui.run(nil, true, home); err == nil || calls != 2 {
		t.Fatal("accepted changed peer")
	}
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 0 {
		t.Fatal("created storage despite changed peer")
	}
}

func TestGuidedAnnouncePrivateOnly(t *testing.T) {
	root, _ := newFixture(t)
	local, peers, _ := guidedFake()
	p := guidedPlan{root: root, name: "Test Drive", local: local, peer: peers[1]}
	session, err := p.session()
	if err != nil || session.identityName != p.name || session.peer != peers[1].IP || session.local != local {
		t.Fatal("identity", err)
	}
	var out bytes.Buffer
	fingerprint := strings.Repeat("b", 64)
	expiry := time.Now().Add(2 * time.Hour)
	live := runtimeInfo{Endpoint: "http://127.0.0.1:47831"}
	if p.announce(&out, live, fingerprint, expiry) == nil || out.Len() != 0 {
		t.Fatal("not private")
	}
	live.Endpoint = "https://" + p.address()
	live.Private = &guidedIdentity{p.name, p.peer.IP.String(), fingerprint, expiry}
	if p.announce(&out, live, "", expiry) == nil || out.Len() != 0 {
		t.Fatal("unverified fingerprint")
	}
	if err := p.announce(&out, live, fingerprint, expiry); err != nil {
		t.Fatal(err)
	}
	cfg, err := readConfig(root)
	if err != nil || !shortActive(cfg) || cfg.Expires-time.Now().Unix() > 120 || cfg.Expires-time.Now().Unix() < 115 {
		t.Fatal("invalid expiry")
	}
	_, code, ok := strings.Cut(out.String(), "One-time code: ")
	if !ok || !strings.Contains(out.String(), fingerprint) {
		t.Fatal("missing pairing details")
	}
	code, _, _ = strings.Cut(code, "\n")
	if len(code) != 7 || code[3] != '-' || !validShortCode(code) {
		t.Fatal("invalid short code")
	}
	if _, err := exchangeBound(root, code, time.Now, pairingBinding(p.peer.IP.String(), strings.Repeat("d", 64))); !errors.Is(err, errDenied) {
		t.Fatal("wrong server accepted")
	}
	if _, err := exchangeBound(root, code, time.Now, pairingBinding("100.64.0.99", fingerprint)); !errors.Is(err, errDenied) {
		t.Fatal("wrong peer accepted")
	}
	if _, err := exchangeBound(root, code, time.Now, pairingBinding(p.peer.IP.String(), fingerprint)); err != nil {
		t.Fatal("failed initial pairing")
	}
	if _, err := exchangeBound(root, code, time.Now, pairingBinding(p.peer.IP.String(), fingerprint)); !errors.Is(err, errDenied) {
		t.Fatal("pairing reused")
	}
}

func TestGuidedPairSnapshot(t *testing.T) {
	root, c := newFixture(t)
	local, peers, _ := guidedFake()
	p := guidedPlan{root: root, name: "Test Drive", local: local, peer: peers[1]}
	id := guidedIdentity{p.name, p.peer.IP.String(), strings.Repeat("b", 64), time.Now().Add(time.Hour)}
	live := runtimeInfo{Workspace: c.Workspace, PID: os.Getpid(), Endpoint: "https://" + p.address(), Private: &id}
	check := func(allowed bool) {
		t.Helper()
		if err := publish(root, "running.json", live); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err := guidedPair(root, c, &out, guidedFake)
		if (err == nil) != allowed || (!allowed && out.Len() != 0) || (allowed && !strings.Contains(out.String(), "One-time code: ")) {
			t.Fatal("unexpected pairing outcome", err)
		}
		cfg, err := readConfig(root)
		if err != nil || shortActive(cfg) != allowed {
			t.Fatal("incorrect pairing state")
		}
	}
	check(false) // stale metadata without an owner
	owner, err := lock(root, "owner.lock", syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	live.Private = nil
	check(false)
	live.Private = &id
	live.Workspace = "different"
	check(false)
	live.Workspace = c.Workspace
	live.Endpoint = "http://127.0.0.1:47831"
	check(false)
	live.Endpoint = "https://" + p.address()
	id.Peer = "100.64.0.5"
	check(false)
	id.Peer = p.peer.IP.String()
	id.Expiry = time.Now().Add(-time.Hour)
	check(false)
	id.Expiry = time.Now().Add(time.Hour)
	check(true)
}

func TestGuidedPairRefusesRedirection(t *testing.T) {
	if guidedTTY(os.Stdin) && guidedTTY(os.Stdout) {
		t.Skip("requires redirection")
	}
	root, c := newFixture(t)
	if err := run([]string{"pair", "short", "--data-dir", root}); err == nil || !strings.Contains(err.Error(), "direct terminal") {
		t.Fatal("did not refuse redirected output")
	}
	current, err := readConfig(root)
	if err != nil || current.CodeHash != c.CodeHash || current.Short != nil {
		t.Fatal("unexpected change on refusal")
	}
	local, peers, _ := guidedFake()
	p := guidedPlan{root: root + "\x1b[2J", name: "Test Drive", local: local, peer: peers[1]}
	live := runtimeInfo{Endpoint: "https://" + p.address(), Private: &guidedIdentity{p.name, p.peer.IP.String(), strings.Repeat("a", 64), time.Now().Add(time.Hour)}}
	if err := p.announce(io.Discard, live, live.Private.Fingerprint, live.Private.Expiry); err == nil || !strings.Contains(err.Error(), "unsafe storage path") {
		t.Fatal("unsafe path accepted")
	}
}

func TestGuidedDefaultAndServiceWarning(t *testing.T) {
	home := guidedParent(t)
	system := filepath.Join(home, ".config", "systemd")
	if err := os.MkdirAll(system, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(system, 0775); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, "Volumi"), 0700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	ui := guidedUI{bufio.NewScanner(strings.NewReader("2\n\n\n\n2\nCREATE\n")), &out, false, guidedFake}
	if err := ui.run(nil, true, home); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Volumi-2") || !strings.Contains(out.String(), "0775") || strings.Contains(out.String(), "Early release") {
		t.Fatal(out.String())
	}
	if info, err := os.Stat(system); err != nil || info.Mode().Perm() != 0775 {
		t.Fatal("setup changed permissions")
	}
}
