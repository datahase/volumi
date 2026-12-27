package main

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"syscall"
	"time"
)

var pilotName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9 ._-]{0,61}[A-Za-z0-9])?$`)

// This is a point query on the existing temporary listener. No DNS lookup,
// broadcast, new port or background daemon is started. The operator supplies
// a friendly alias, never an inferred hostname or a local directory name.
func (s *testSession) setIdentity(name, listen string) error {
	addr, err := netip.ParseAddrPort(listen)
	if err != nil || !s.peer.IsValid() || addr.Addr() != s.local || addr.Port() != 47831 || !pilotName.MatchString(name) {
		return errors.New("test-identity requires test-tailnet-tls, explicit port 47831 and a short alphanumeric display name")
	}
	s.identityName = name
	return nil
}

type pilotIdentity struct {
	peer             netip.Addr
	name, leafSHA256 string
}

// The trusted startup line provides the independent pin. A nonce prevents a
// cached answer being used for discovery, but a returned fingerprint alone
// does not authenticate any service. Never send pairing codes in this query.
func (g *gateway) showIdentity(w http.ResponseWriter, r *http.Request) {
	id := g.identity
	remote, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || remote.Addr().Unmap() != id.peer || r.TLS == nil || !r.TLS.HandshakeComplete || r.TLS.Version != tls.VersionTLS13 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	nonce, ok := strings.CutPrefix(r.URL.RawQuery, "nonce=")
	if !ok || !validHex(nonce, 32) || strings.ToLower(nonce) != nonce || r.ContentLength != 0 || len(r.TransferEncoding) != 0 ||
		len(r.Header.Values("Authorization")) > 0 || len(r.Header.Values(holdHeader)) > 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	lockFile, err := lock(g.root, "auth.lock", syscall.LOCK_SH)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer lockFile.Close()
	c, err := readConfig(g.root)
	if err != nil || c.Workspace != g.workspace {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	// Availability is advisory. Only POST /v1/pair atomically validates
	// and consumes the code. Nothing here creates or refreshes credentials.
	reply := map[string]any{
		"service": "volumi", "version": 1, "name": id.name, "workspace": g.workspace, "nonce": nonce,
		"leafSHA256": id.leafSHA256, "pairingAvailable": c.CodeHash != "" && time.Now().Unix() < c.Expires && len(c.Devices) < maxDevices,
	}
	if c.Short != nil {
		reply["shortPairing"] = true
		reply["pairingAvailable"] = shortActive(c)
	}
	_ = json.NewEncoder(w).Encode(reply)
}
