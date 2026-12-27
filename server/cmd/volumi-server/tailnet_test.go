package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestTestSessionFlags(t *testing.T) {
	const local = "100.64.1.2:0"
	const peer = "100.127.255.254"
	for _, tc := range []struct {
		action, listen, cert, key, peer string
		tls, owner, valid               bool
	}{
		{"serve", local, "", "", peer, true, true, true},
		{"serve", local, "", "", peer, true, false, true},
		{"serve", local, "", "", "", true, true, false},
		{"serve", local, "", "", "100.64.1.2", true, true, false},
		{"serve", local, "", "", "100.128.1.2", true, true, false},
		{"serve", local, "", "", "100.63.255.255", true, true, false},
		{"serve", local, "", "", "127.0.0.1", true, true, false},
		{"serve", local, "", "", "::ffff:100.64.1.1", true, true, false},
		{"serve", local, "a", "b", peer, true, true, false},
		{"serve", local, "", "", peer, false, true, false},
		{"serve", "0.0.0.0:0", "", "", peer, true, true, false},
		{"serve", "private:443", "", "", peer, true, true, false},
		{"serve", "192.168.1.2:0", "", "", peer, true, true, false},
		{"serve", "127.0.0.1:0", "", "", peer, true, true, false},
		{"serve", "127.0.0.1:0", "", "", "", false, true, true},
		{"status", local, "", "", peer, true, false, false},
		{"init", local, "", "", "", false, true, false},
	} {
		s, err := newTestSession(tc.action, tc.listen, tc.cert, tc.key, tc.peer, tc.tls, tc.owner)
		if (err == nil) != tc.valid || tc.valid && (s.stdinOwner != tc.owner || s.peer.IsValid() != tc.tls) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

type testPeer struct {
	net.Conn
	ip net.IP
}

func (c testPeer) RemoteAddr() net.Addr { return &net.TCPAddr{IP: c.ip, Port: 12345} }

type scriptedListener struct {
	net.Listener
	queue []net.Conn
}

func (l *scriptedListener) Accept() (net.Conn, error) {
	if len(l.queue) == 0 {
		return nil, net.ErrClosed
	}
	c := l.queue[0]
	l.queue = l.queue[1:]
	return c, nil
}

func TestRejectBeforeTLS(t *testing.T) {
	bad, observer := net.Pipe()
	defer observer.Close()
	defer bad.Close()
	good, client := net.Pipe()
	defer good.Close()
	defer client.Close()
	l := peerListener{&scriptedListener{queue: []net.Conn{
		testPeer{bad, net.ParseIP("100.64.1.99")}, testPeer{good, net.ParseIP("100.64.1.8")},
	}}, netip.MustParseAddr("100.64.1.8")}
	c, err := l.Accept()
	if err != nil || c.(testPeer).Conn != good {
		t.Fatal("peer mismatch", err)
	}
	observer.SetDeadline(time.Now().Add(time.Second))
	if n, err := observer.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatal("bad peer saw data or timeout", n, err)
	}
	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
}

func TestEphemeralCertificate(t *testing.T) {
	ip := netip.MustParseAddr("100.64.1.2")
	now := time.Now().Truncate(time.Second)
	cfg, text, err := ephemeralTLS(ip, now)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" || len(rest) != 0 || strings.Contains(string(raw), "PRIVATE") {
		t.Fatal("expected single public certificate")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil || leaf.IsCA || len(leaf.IPAddresses) != 1 || leaf.VerifyHostname(ip.String()) != nil || leaf.VerifyHostname("100.64.1.1") == nil || !leaf.NotAfter.Equal(now.Add(2*time.Hour)) || !leaf.NotBefore.Equal(now.Add(-time.Minute)) {
		t.Fatal("unexpected leaf", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	opts := x509.VerifyOptions{DNSName: ip.String(), Roots: roots, CurrentTime: now}
	if _, err := leaf.Verify(opts); err != nil {
		t.Fatal(err)
	}
	opts.CurrentTime = now.Add(3 * time.Hour)
	if _, err := leaf.Verify(opts); err == nil {
		t.Fatal("expired cert accepted")
	}
	second, pub2, err := ephemeralTLS(ip, now)
	if err != nil || pub2 == text {
		t.Fatal("expected fresh identity", err)
	}
	for _, tc := range []struct {
		cfg     *tls.Config
		version uint16
		success bool
	}{
		{cfg, tls.VersionTLS13, true}, {second, tls.VersionTLS13, false}, {cfg, tls.VersionTLS12, false},
	} {
		a, b := net.Pipe()
		until := time.Now().Add(2 * time.Second)
		a.SetDeadline(until)
		b.SetDeadline(until)
		server := tls.Server(a, tc.cfg)
		client := tls.Client(b, &tls.Config{ServerName: ip.String(), RootCAs: roots, MaxVersion: tc.version})
		done := make(chan error, 1)
		go func() { done <- server.Handshake() }()
		err := client.Handshake()
		b.Close()
		srvErr := <-done
		a.Close()
		if (err == nil) != tc.success || (srvErr == nil) != tc.success {
			t.Fatalf("unexpected TLS result: %v %v", err, srvErr)
		}
	}
}

func TestOwnerEOF(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	r, w := io.Pipe()
	defer r.Close()
	go watchOwner(r, stop)
	if _, err := w.Write([]byte("still owned")); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("early shutdown")
	}
	w.Close()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("EOF failed to cancel")
	}
}
