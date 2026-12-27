package main

import (
	"bufio"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"
)

const identityAddress = "100.64.0.2:47831"
const identityPeer = "100.65.2.3"
const identityNonce = "aabbccddeeff00112233445566778899"
const identityRoute = "/v1/identity?nonce=" + identityNonce

func TestIdentityExplicit(t *testing.T) {
	local, err := newTestSession("serve", "127.0.0.1:47831", "", "", "", false, false)
	if err != nil || local.setIdentity("A", "127.0.0.1:47831") == nil {
		t.Fatal("enabled on local HTTP")
	}
	s, err := newTestSession("serve", identityAddress, "", "", identityPeer, true, true)
	if err != nil || s.identityName != "" {
		t.Fatal(err)
	}
	for _, bad := range []string{"", " x", "x ", "a\nb", "../x", "\u202e", strings.Repeat("z", 64), "z-"} {
		if s.setIdentity(bad, identityAddress) == nil {
			t.Fatal("accepted unsafe name")
		}
	}
	for _, addr := range []string{"100.64.0.2:0", "100.64.0.3:47831", "127.0.0.1:47831", ":47831"} {
		if s.setIdentity("Jetson", addr) == nil {
			t.Fatal("wrong address", addr)
		}
	}
	for _, name := range []string{"A", "Jetson.dev-10", "Home storage 1", strings.Repeat("a", 63)} {
		if s.setIdentity(name, identityAddress) != nil || s.identityName != name {
			t.Fatal("valid name refused", name)
		}
	}
}

func TestIdentityProbeRequiresTargetPeerAndNonce(t *testing.T) {
	root, c := newFixture(t)
	g, _ := openFixtureGateway(t, root, c)
	probe := func(method, route, remote, auth string, tlsState *tls.ConnectionState) int {
		req := httptest.NewRequest(method, route, nil)
		req.RemoteAddr = remote + ":1000"
		req.TLS = tlsState
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		return w.Code
	}
	state := &tls.ConnectionState{HandshakeComplete: true, Version: tls.VersionTLS13}
	if probe("GET", identityRoute, identityPeer, "", state) != 401 {
		t.Fatal("enabled by default")
	}
	g.identity = &pilotIdentity{peer: netip.MustParseAddr(identityPeer), name: "Jetson", leafSHA256: strings.Repeat("0", 64)}
	if probe("GET", identityRoute, identityPeer, "", nil) != 403 ||
		probe("GET", identityRoute, identityPeer, "", &tls.ConnectionState{HandshakeComplete: true, Version: tls.VersionTLS12}) != 403 ||
		probe("GET", identityRoute, "100.65.2.4", "", state) != 403 ||
		probe("POST", identityRoute, identityPeer, "", state) != 405 ||
		probe("GET", identityRoute, identityPeer, "Bearer ignored", state) != 400 {
		t.Fatal("unsafe disclosure")
	}
	for _, route := range []string{"/v1/identity", "/v1/identity?nonce=1", identityRoute + "&nonce=" + identityNonce, identityRoute + "&x=1", "/v1/identity?nonce=" + strings.ToUpper(identityNonce)} {
		if probe("GET", route, identityPeer, "", state) != 400 {
			t.Fatal("accepted malformed nonce")
		}
	}
}

// Exercise real TLS over memory pipes. No sockets are bound or external
// peers contacted. Authenticate the leaf using a separately supplied pin.
func TestIdentityPinnedPairingOverPipe(t *testing.T) {
	root, c := newFixture(t)
	g, _ := openFixtureGateway(t, root, c)
	ip := netip.MustParseAddrPort(identityAddress).Addr()
	cfg, _, err := ephemeralTLS(ip, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	der := cfg.Certificates[0].Certificate[0]
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	g.identity = &pilotIdentity{peer: netip.MustParseAddr(identityPeer), name: "Private Jetson", leafSHA256: hash(string(der))}
	probe := func(available bool) {
		t.Helper()
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		a.SetDeadline(time.Now().Add(3 * time.Second))
		b.SetDeadline(time.Now().Add(3 * time.Second))
		server := tls.Server(a, cfg)
		client := tls.Client(b, &tls.Config{RootCAs: roots, ServerName: ip.String(), MinVersion: tls.VersionTLS13})
		done := make(chan error, 1)
		go func() {
			req, err := http.ReadRequest(bufio.NewReader(server))
			if err != nil {
				done <- err
				return
			}
			state := server.ConnectionState()
			req.TLS = &state
			req.RemoteAddr = identityPeer + ":45000"
			w := httptest.NewRecorder()
			g.ServeHTTP(w, req)
			response := w.Result()
			response.ContentLength = int64(w.Body.Len())
			done <- response.Write(server)
		}()
		if err := client.Handshake(); err != nil {
			t.Fatal(err)
		}
		got := sha256.Sum256(client.ConnectionState().PeerCertificates[0].Raw)
		pin := hex.EncodeToString(got[:])
		if pin != g.identity.leafSHA256 {
			t.Fatal("incorrect pin")
		}
		req, err := http.NewRequest("GET", "https://"+identityAddress+identityRoute, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := req.Write(client); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(client), req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatal(resp.StatusCode)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 2048))
		if err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		want := map[string]any{"service": "volumi", "version": float64(1), "name": "Private Jetson", "leafSHA256": pin, "nonce": identityNonce, "workspace": c.Workspace, "pairingAvailable": available}
		if json.Unmarshal(raw, &result) != nil || !reflect.DeepEqual(result, want) {
			t.Fatal("identity fields invalid")
		}
	}
	probe(false)
	code, err := createCode(root)
	if err != nil {
		t.Fatal(err)
	}
	probe(true)
	if _, err := exchange(root, code); err != nil {
		t.Fatal(err)
	}
	probe(false)
}
