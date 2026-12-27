package main

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestServiceInstallIsolated(t *testing.T) {
	root, c := newFixture(t)
	real, e := filepath.EvalSymlinks(root)
	if e != nil {
		t.Fatal(e)
	}
	f := serviceFiles{guidedParent(t), "/opt/volumi/bin/volumi-server"}
	s := serviceSpec{real, "", identityAddress, identityPeer, "Desk"}
	if e = f.install(s); e != nil {
		t.Fatal(e)
	}
	a, e := f.load()
	if e != nil || a.Spec.Workspace != c.Workspace {
		t.Fatal(e)
	}
	session, end, e := a.tlsSession()
	if e != nil || !end.After(time.Now().Add(24*time.Hour)) || session.serviceTLS.MinVersion != tls.VersionTLS13 {
		t.Fatal("TLS", e)
	}
	if e = f.install(s); e != nil {
		t.Fatal(e)
	}
	b, e := f.load()
	if e != nil || !bytes.Equal(a.Certificate, b.Certificate) || !bytes.Equal(a.Private, b.Private) {
		t.Fatal("changed on reinstall")
	}
	body, e := os.ReadFile(f.unit())
	if e != nil || bytes.Contains(body, a.Private) || strings.Contains(string(body), identityPeer) || !bytes.Contains(body, []byte("WantedBy=default.target")) {
		t.Fatal("unit")
	}
	s.Name = "Other"
	if f.install(s) == nil {
		t.Fatal("overwritten")
	}
	b.Private[0] ^= 1
	if _, _, e = b.tlsSession(); e == nil {
		t.Fatal("damaged key")
	}
	if e = os.WriteFile(f.unit(), []byte("foreign"), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = f.load(); e == nil || f.install(s) == nil {
		t.Fatal("foreign unit")
	}
	if data, _ := os.ReadFile(f.unit()); string(data) != "foreign" {
		t.Fatal("clobbered unit")
	}
}
func TestServiceRenewAndRollback(t *testing.T) {
	root, _ := newFixture(t)
	real, e := filepath.EvalSymlinks(root)
	if e != nil {
		t.Fatal(e)
	}
	f := serviceFiles{guidedParent(t), "/opt/volumi/bin/volumi-server"}
	if e = f.install(serviceSpec{real, "", identityAddress, identityPeer, "Desk"}); e != nil {
		t.Fatal(e)
	}
	first, _ := f.load()
	if _, e = f.rollback(); e == nil {
		t.Fatal("rolled back to nothing")
	}
	running, e := lock(real, "owner.lock", syscall.LOCK_EX|syscall.LOCK_NB)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.renew(); e == nil {
		t.Fatal("renewed under a running server")
	}
	running.Close()
	if now, _ := f.load(); !bytes.Equal(now.Private, first.Private) {
		t.Fatal("refusal changed the identity")
	}
	next, e := f.renew()
	if e != nil {
		t.Fatal(e)
	}
	now, e := f.load()
	if e != nil || !bytes.Equal(now.Certificate, next.Certificate) || bytes.Equal(now.Private, first.Private) || now.Spec != first.Spec {
		t.Fatal("renew", e)
	}
	if _, _, e = now.tlsSession(); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"private.json", previousIdentity} {
		if i, e := os.Stat(filepath.Join(f.dir(), name)); e != nil || i.Mode().Perm() != 0600 {
			t.Fatal(name, e)
		}
	}
	if _, e = f.rollback(); e != nil {
		t.Fatal(e)
	}
	if now, _ = f.load(); !bytes.Equal(now.Certificate, first.Certificate) || !bytes.Equal(now.Private, first.Private) {
		t.Fatal("rollback")
	}
}
func TestServiceBoundaries(t *testing.T) {
	for _, bad := range []string{"0.0.0.0:47831", "127.0.0.1:47831", "192.168.1.1:47831", "100.77.0.2:1234", "100.100.100.100:47831"} {
		if _, e := (serviceSpec{Listen: bad, Peer: identityPeer, Name: "Desk"}).session(); e == nil {
			t.Fatal("unsafe bind")
		}
	}
	for _, p := range []string{"./bin", "/bin/evil%h", "/bin/a\nExecStart=/bin/bad", "/tmp/a/../b"} {
		if _, e := (serviceFiles{Binary: p}).render(); e == nil {
			t.Fatal("unsafe command")
		}
	}
	home := guidedParent(t)
	if e := os.Symlink(t.TempDir(), filepath.Join(home, ".config")); e != nil {
		t.Fatal(e)
	}
	if secureParents(home, true) == nil {
		t.Fatal("linked config")
	}
}
func TestShortGatewayBoundToPrivatePeer(t *testing.T) {
	root, c := newFixture(t)
	code, e := issueBoundShort(root, time.Now, pairingBinding(identityPeer, strings.Repeat("a", 64)))
	if e != nil {
		t.Fatal(e)
	}
	g := gateway{root: root, workspace: c.Workspace}
	body, _ := json.Marshal(map[string]string{"code": code})
	call := func(remote string, version uint16) int {
		r := httptest.NewRequest("POST", "/v1/pair", bytes.NewReader(body))
		r.RemoteAddr = remote + ":1234"
		if version != 0 {
			r.TLS = &tls.ConnectionState{HandshakeComplete: true, Version: version}
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code
	}
	if call(identityPeer, tls.VersionTLS13) != 403 {
		t.Fatal("missing identity accepted")
	}
	g.identity = &pilotIdentity{name: "Desk", leafSHA256: strings.Repeat("a", 64), peer: netip.MustParseAddr(identityPeer)}
	if call(identityPeer, 0) != 403 || call(identityPeer, tls.VersionTLS12) != 403 || call("100.64.2.1", tls.VersionTLS13) != 403 {
		t.Fatal("transport accepted")
	}
	if call(identityPeer, tls.VersionTLS13) != 200 || call(identityPeer, tls.VersionTLS13) != 401 {
		t.Fatal("accept/replay")
	}
}

// Exercise the actual gateway over TLS. Inject only the allowed loopback
// address for this fixture. Production private-listener policy stays intact.
func TestShortTLSRotation(t *testing.T) {
	root, cfg := newFixture(t)
	g := gateway{root: root, workspace: cfg.Workspace}
	ready := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-ready
		g.ServeHTTP(w, r)
	}))
	defer srv.Close()
	pin := sha256.Sum256(srv.Certificate().Raw)
	id := &pilotIdentity{name: "Desk", leafSHA256: hex.EncodeToString(pin[:]), peer: netip.MustParseAddr("127.0.0.1")}
	g.identity = id
	close(ready)
	now := time.Now()
	issue := func() string {
		code, err := issueBoundShort(root, func() time.Time { return now }, pairingBinding(id.peer.String(), id.leafSHA256))
		if err != nil {
			t.Fatal(err)
		}
		return code
	}
	old, current := issue(), issue()
	client := srv.Client()
	client.Timeout = 3 * time.Second
	post := func(code string, want int) {
		body, _ := json.Marshal(map[string]string{"code": code})
		resp, err := client.Post(srv.URL+"/v1/pair", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.TLS.Version != tls.VersionTLS13 || sha256.Sum256(resp.TLS.PeerCertificates[0].Raw) != pin || resp.StatusCode != want || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected pairing response status %d, want %d", resp.StatusCode, want)
		}
		if want == 200 {
			var out map[string]string
			if json.NewDecoder(resp.Body).Decode(&out) != nil || !validHex(out["token"], 64) || out["workspace"] != cfg.Workspace {
				t.Fatal("invalid session")
			}
		}
	}
	post(old, 401)
	state, err := readConfig(root)
	if err != nil || state.Short == nil || state.Short.Tries != 1 || len(state.Devices) != 0 {
		t.Fatal("rotation state")
	}
	time.Sleep(time.Until(time.UnixMilli(state.Short.NextMS)))
	post(strings.ToLower(strings.ReplaceAll(current, "-", " ")), 200)
	post(current, 401)
}

// The Mac is often asleep when the server starts by itself.
func TestServiceStartsWithoutMac(t *testing.T) {
	s := serviceSpec{Listen: identityAddress, Peer: identityPeer, Name: "Desk"}
	at := func(ip string, peers ...guidedPeer) func() (netip.Addr, []guidedPeer, error) {
		return func() (netip.Addr, []guidedPeer, error) { return netip.MustParseAddr(ip), peers, nil }
	}
	own := netip.MustParseAddrPort(identityAddress).Addr().String()
	if s.network(at(own), true) == nil || s.network(at("100.77.0.9"), false) == nil {
		t.Fatal("wrong address accepted")
	}
	if e := s.network(at(own), false); e != nil {
		t.Fatal(e)
	}
	if e := s.network(at(own, guidedPeer{"Mac", netip.MustParseAddr(identityPeer)}), true); e != nil {
		t.Fatal(e)
	}
}

func TestServiceExpiredCertificate(t *testing.T) {
	r, e := buildRecord(serviceSpec{Listen: identityAddress, Peer: identityPeer, Name: "Desk"})
	if e != nil {
		t.Fatal(e)
	}
	leaf, e := x509.ParseCertificate(r.Certificate)
	if e != nil {
		t.Fatal(e)
	}
	key, e := x509.ParsePKCS8PrivateKey(r.Private)
	if e != nil {
		t.Fatal(e)
	}
	if text := r.describe(time.Now()); strings.Contains(text, "expired") || !strings.Contains(text, hash(string(r.Certificate))) {
		t.Fatal(text)
	}
	leaf.NotBefore, leaf.NotAfter = time.Now().Add(-48*time.Hour), time.Now().Add(-time.Hour)
	if r.Certificate, e = x509.CreateCertificate(rand.Reader, leaf, leaf, key.(crypto.Signer).Public(), key); e != nil {
		t.Fatal(e)
	}
	if _, _, e = r.tlsSession(); e == nil {
		t.Fatal("served an expired certificate")
	}
	if text := r.describe(time.Now()); !strings.Contains(text, "expired") {
		t.Fatal(text)
	}
}

func TestServiceParentPreflight(t *testing.T) {
	home := guidedParent(t)
	check := func(approve func(string) bool) error { return checkParents(home, false, true, approve) }
	if err := check(nil); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(home, ".config", "systemd")
	child := filepath.Join(base, "user")
	if _, err := os.Stat(filepath.Dir(base)); !os.IsNotExist(err) {
		t.Fatal("preview created config")
	}
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{base, child} {
		if err := os.Chmod(d, 0775); err != nil {
			t.Fatal(err)
		}
	}
	for _, fn := range []func(string) bool{nil, func(string) bool { return false }} {
		if err := check(fn); err == nil || !strings.Contains(err.Error(), base) || !strings.Contains(err.Error(), "0775") {
			t.Fatal(err)
		}
		for _, d := range []string{base, child} {
			if i, err := os.Stat(d); err != nil || i.Mode().Perm() != 0775 {
				t.Fatal("changed without consent")
			}
		}
	}
	var asked []string
	if err := check(func(d string) bool { asked = append(asked, d); return true }); err != nil || len(asked) != 2 || asked[0] != base || asked[1] != child {
		t.Fatal(asked, err)
	}
	if err := check(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "volumi-server")); !os.IsNotExist(err) {
		t.Fatal("created private folder")
	}
	if err := os.Chmod(child, 0777); err != nil {
		t.Fatal(err)
	}
	if check(func(string) bool { t.Fatal("offered world writable repair"); return true }) == nil {
		t.Fatal("world writable")
	}
	if err := os.Rename(child, child+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child+".saved", child); err != nil {
		t.Fatal(err)
	}
	if check(nil) == nil {
		t.Fatal("accepted link")
	}
}

func TestServiceRejectsForeignOwner(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("requires regular user")
	}
	if err := checkParents("/usr", false, true, nil); err == nil || !strings.Contains(err.Error(), "owned by you") {
		t.Fatal(err)
	}
}
