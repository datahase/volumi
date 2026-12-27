package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"syscall"
)

const holdHeader = "X-Volumi-Hold"

// The client generates a new, private 256-bit value for each mount. Bind it
// to both existing authorities. Neither the bearer nor the mount secret goes
// into the persisted record. This is an exclusive writer hold, not a TTL.
func (c *config) holdKey(r *http.Request, token string) (string, bool) {
	values := r.Header.Values(holdHeader)
	if len(values) != 1 || !validHex(values[0], 64) || strings.ToLower(values[0]) != values[0] {
		return "", false
	}
	return c.Workspace + ":" + token + ":" + values[0], true
}

func (c *config) admits(r *http.Request, token string) bool {
	if len(r.Header.Values(holdHeader)) != 0 {
		key, ok := c.holdKey(r, token)
		// Never downgrade a delayed request from an old mount to an
		// ordinary write, including when no mount currently holds the store.
		return ok && matches(c.HoldHash, key)
	}
	// Independent authenticated readers can still verify remote bytes.
	// Reject all mutations, including future POST endpoints, by default.
	return c.HoldHash == "" || r.Method == http.MethodGet
}

// Every ordinary request holds auth.lock shared through dispatch. Switching
// the writer under the exclusive lock drains admitted writes before observing
// the revision and prevents release from overtaking a publication. Revocation
// invalidates the bearer but never silently hands the store to another writer.
// A lost mount key or revoked owner leaves the fixture fenced across restarts.
func (g *gateway) changeHold(w http.ResponseWriter, r *http.Request, token string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.ContentLength != 0 || len(r.TransferEncoding) != 0 || r.URL.RawQuery != "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var c config
	l := g.authenticate(w, r, token, syscall.LOCK_EX, &c)
	if l == nil {
		return
	}
	defer l.Close()
	key, ok := c.holdKey(r, token)
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	release := r.URL.Path == "/v1/release"
	if (release || c.HoldHash != "") && !matches(c.HoldHash, key) {
		w.WriteHeader(http.StatusConflict)
		return
	}
	store, ok := g.handler.(interface{ SessionRevision() (uint64, error) })
	if !ok {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	rev, err := store.SessionRevision()
	if err != nil || r.Context().Err() != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if release {
		c.Format, c.HoldHash = 1, ""
	} else {
		c.Format, c.HoldHash = 2, hash(key)
	}
	// Even a duplicate acquisition must retry the sync boundary. An
	// ambiguous prior publication may have reached rename but failed sync.
	if err := publish(g.root, "server.json", c); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if release {
		_ = json.NewEncoder(w).Encode(map[string]bool{"released": true})
	} else {
		_ = json.NewEncoder(w).Encode(map[string]any{"held": true, "revision": rev})
	}
}
