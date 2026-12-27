package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"time"
)

type testSession struct {
	local, peer  netip.Addr
	stdinOwner   bool
	identityName string
	serviceTLS   *tls.Config
}

func newTestSession(action, listen, cert, key, peer string, ephemeral, owner bool) (testSession, error) {
	var session testSession
	if (ephemeral || peer != "" || owner) && action != "serve" {
		return session, errors.New("test listener flags require serve")
	}
	session.stdinOwner = owner
	if !ephemeral {
		if peer != "" {
			return session, errors.New("test-peer requires test-tailnet-tls")
		}
		return session, nil
	}
	addr, err := netip.ParseAddrPort(listen)
	allowed := netip.MustParsePrefix("100.64.0.0/10")
	remote, peerErr := netip.ParseAddr(peer)
	if err != nil || peerErr != nil || !allowed.Contains(addr.Addr()) || !allowed.Contains(remote) || remote == addr.Addr() || cert != "" || key != "" {
		return session, errors.New("test-tailnet-tls requires distinct numeric 100.64/10 listen and test-peer addresses without certificate flags")
	}
	session.local, session.peer = addr.Addr(), remote
	return session, nil
}

// The public leaf is returned only over the process startup channel. Its
// authenticity depends on transporting that line over a trusted channel.
// A source address filter is supplementary to the existing pairing and
// bearer checks. It does not attest to the host's routing or VPN identity.
func ephemeralTLS(ip netip.Addr, now time.Time) (*tls.Config, string, error) {
	return privateTLS(ip, now, 2*time.Hour)
}

func privateTLS(ip netip.Addr, now time.Time, duration time.Duration) (*tls.Config, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, "", err
	}
	t := &x509.Certificate{
		SerialNumber: serial.Add(serial, big.NewInt(1)), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(duration),
		IPAddresses: []net.IP{ip.AsSlice()}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	if err != nil {
		return nil, "", err
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, SessionTicketsDisabled: true}
	public := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return cfg, base64.StdEncoding.EncodeToString(public), nil
}

// Place this listener underneath tls.NewListener. Reject mismatches before
// net/http obtains a connection, without reading a single byte.
type peerListener struct {
	net.Listener
	peer netip.Addr
}

func (l peerListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		remote, ok := conn.RemoteAddr().(*net.TCPAddr)
		if ok && remote != nil && remote.AddrPort().Addr().Unmap() == l.peer {
			return conn, nil
		}
		conn.Close()
	}
}

func watchOwner(in io.Reader, stop context.CancelFunc) {
	_, _ = io.Copy(io.Discard, in)
	stop()
}
