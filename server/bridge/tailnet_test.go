package bridge

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"volumi.local/server/drive"
)

func localLeaf(t *testing.T, mode string) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("100.84.9.3")}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true,
	}
	switch mode {
	case "expired":
		tmpl.NotAfter = now.Add(-time.Minute)
	case "future":
		tmpl.NotBefore = now.Add(time.Minute)
	case "client":
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	case "ca":
		tmpl.IsCA = true
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func handshakeOffline(t *testing.T, cfg *tls.Config, cert tls.Certificate, version uint16) error {
	t.Helper()
	x, y := net.Pipe()
	defer x.Close()
	defer y.Close()
	deadline := time.Now().Add(2 * time.Second)
	x.SetDeadline(deadline)
	y.SetDeadline(deadline)
	server := tls.Server(x, &tls.Config{Certificates: []tls.Certificate{cert}, MaxVersion: version})
	done := make(chan error, 1)
	go func() { done <- server.Handshake() }()
	client := tls.Client(y, cfg)
	err := client.Handshake()
	y.Close()
	serverErr := <-done
	if err == nil && serverErr != nil {
		t.Fatal(serverErr)
	}
	return err
}

func TestTailnetTLS(t *testing.T) {
	const endpoint = "https://100.84.9.3:9443"
	cert, leaf := localLeaf(t, "")
	other, otherLeaf := localLeaf(t, "")
	c, err := NewTestTailnet(endpoint, "fixture", "test", leaf)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	transport := c.http.Transport.(*http.Transport)
	cfg := transport.TLSClientConfig
	if cfg.InsecureSkipVerify || transport.Proxy != nil || cfg.ServerName != "100.84.9.3" || cfg.MinVersion != tls.VersionTLS13 || cfg.RootCAs == nil || len(cfg.RootCAs.Subjects()) != 1 {
		t.Fatal("invalid transport scope")
	}
	if err = handshakeOffline(t, cfg, cert, tls.VersionTLS13); err != nil {
		t.Fatal(err)
	}
	if err = handshakeOffline(t, cfg, other, tls.VersionTLS13); err == nil {
		t.Fatal("untrusted leaf")
	}
	if err = handshakeOffline(t, cfg, cert, tls.VersionTLS12); err == nil {
		t.Fatal("downgrade")
	}
	// Even if an extra trust anchor were present, the leaf pin still applies.
	clone := cfg.Clone()
	clone.RootCAs = cfg.RootCAs.Clone()
	otherCert, err := x509.ParseCertificate(other.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	clone.RootCAs.AddCert(otherCert)
	if err = handshakeOffline(t, clone, other, tls.VersionTLS13); err == nil {
		t.Fatal("pin bypassed")
	}
	if _, err := NewTestTailnet("https://100.84.9.4:9443", "fixture", "test", leaf); err == nil {
		t.Fatal("wrong IP accepted")
	}
	invalid := [][]byte{nil, []byte("malformed"), append([]byte("text"), leaf...), append(append([]byte{}, leaf...), otherLeaf...)}
	for _, mode := range []string{"expired", "future", "client", "ca"} {
		_, bad := localLeaf(t, mode)
		invalid = append(invalid, bad)
	}
	for i, bad := range invalid {
		if _, err := NewTestTailnet(endpoint, "fixture", "test", bad); err == nil {
			t.Fatal(i)
		}
	}
}

func TestTailnetJournal(t *testing.T) {
	const endpoint = "https://100.84.9.3:9443"
	_, leaf := localLeaf(t, "")
	_, rotated := localLeaf(t, "")
	root := privatePath(t)
	first, err := NewTestTailnet(endpoint, "fixture", "test", leaf)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewTestTailnet(endpoint, "fixture", "test", rotated)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err = first.Open(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	if err = second.Open(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(drive.Mutation{ID: strings.Repeat("a", 32), Ops: []drive.Operation{{Path: "/x", Kind: "create"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = second.journal.publish(record{Workspace: "fixture", State: "pending", Endpoint: second.journalEndpoint, Body: body}); err != nil {
		t.Fatal(err)
	}
	if err = second.Close(); err != nil {
		t.Fatal(err)
	}
	// Inspect only the journal, never make a request to the synthetic endpoint.
	for _, wrong := range []string{first.journalEndpoint, endpoint, strings.Replace(second.journalEndpoint, ":9443", ":8443", 1)} {
		if _, err = openJournal(root, "fixture", wrong); !errors.Is(err, ErrJournal) {
			t.Fatal(err)
		}
	}
	j, err := openJournal(root, "fixture", second.journalEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer j.directory.Close()
	if j.current.State != "pending" || string(j.current.Body) != string(body) {
		t.Fatal("request changed")
	}
}
