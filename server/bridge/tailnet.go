package bridge

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net/http"
	"net/netip"
	"strings"
)

// TestTailnetEndpoint is a syntactic scope check only. An address in the
// shared range by itself does not prove the route belongs to Tailscale.
func TestTailnetEndpoint(endpoint string) bool {
	ap, err := netip.ParseAddrPort(strings.TrimPrefix(endpoint, "https://"))
	return err == nil && ap.Port() != 0 && endpoint == "https://"+ap.String() &&
		netip.MustParsePrefix("100.64.0.0/10").Contains(ap.Addr())
}

// NewTestTailnet is opt-in for the synthetic NFS helper. Only the exact
// out-of-band public leaf is trusted. No system anchors, redirects or proxy.
func NewTestTailnet(endpoint, workspace, token string, leafPEM []byte) (*Client, error) {
	invalid := errors.New("invalid test tailnet endpoint or public server leaf")
	if !TestTailnetEndpoint(endpoint) || len(leafPEM) > 6144 || !bytes.HasPrefix(leafPEM, []byte("-----BEGIN CERTIFICATE-----")) || bytes.Count(leafPEM, []byte("-----BEGIN")) != 1 {
		return nil, invalid
	}
	block, rest := pem.Decode(leafPEM)
	if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil, invalid
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil || leaf.IsCA {
		return nil, invalid
	}
	ap, _ := netip.ParseAddrPort(strings.TrimPrefix(endpoint, "https://"))
	ip := ap.Addr().String()
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	// Validate before touching a journal. TLS repeats all standard validation
	// at handshake time, including IP SAN, expiration and server usage.
	if _, err = leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: ip}); err != nil {
		return nil, invalid
	}
	client, err := New(endpoint, workspace, token)
	if err != nil {
		return nil, err
	}
	cfg := client.http.Transport.(*http.Transport).TLSClientConfig
	cfg.RootCAs = roots
	cfg.ServerName = ip
	cfg.VerifyConnection = func(state tls.ConnectionState) error {
		if len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 || !bytes.Equal(state.PeerCertificates[0].Raw, leaf.Raw) {
			return invalid
		}
		return nil
	}
	digest := sha256.Sum256(leaf.Raw)
	// The fragment is only an on-disk replay binding. Never transmit it. Old
	// clients and different leaves cannot replay an unresolved request. Idle
	// journals have no endpoint binding and may follow a certificate rotation.
	client.journalEndpoint = endpoint + "#leaf-sha256=" + hex.EncodeToString(digest[:])
	return client, nil
}
