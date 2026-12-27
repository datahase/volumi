package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

func TestPinnedWebDAVInput(t *testing.T) {
	const ep = "https://100.64.1.2:47831"
	ws, token := strings.Repeat("a", 32), strings.Repeat("b", 64)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("100.64.1.2")}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	line := base64.StdEncoding.EncodeToString(leaf)
	input := line + "\n" + token + "\n"
	client, err := bridgeClient(ep, ws, true, strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	client.Close()
	legacy, err := bridgeClient("http://127.0.0.1:19000", "legacy", false, strings.NewReader("fixture\n"))
	if err != nil {
		t.Fatal(err)
	}
	legacy.Close()
	for _, tc := range []struct{ server, workspace, input string }{
		{ep, ws, token + "\n"}, {ep, ws, "\n" + token + "\n"}, {ep, ws, input + "\n"}, {ep, ws, strings.TrimSuffix(input, "\n")},
		{ep, ws, strings.Repeat("A", 8193) + "\n" + token + "\n"}, {ep, ws, "!" + input}, {ep, ws, line + "\r\n" + token + "\n"},
		{ep, ws, line + "\n" + strings.Repeat("z", 64) + "\n"}, {ep, ws, line + "\n" + "short\n"}, {ep, "other", input},
		{"https://100.64.1.3:47831", ws, input}, {"https://100.64.1.2:443", ws, input}, {"http://127.0.0.1:47831", ws, input},
	} {
		c, err := bridgeClient(tc.server, tc.workspace, true, strings.NewReader(tc.input))
		if c != nil || err == nil || strings.Contains(err.Error(), token) || strings.Contains(err.Error(), line) {
			t.Fatal("invalid pinned request accepted or disclosed")
		}
	}
}
