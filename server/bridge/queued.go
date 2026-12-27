package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"volumi.local/server/drive"
)

// UseStableMutations opts a matched client into one round trip under the
// same hold. Never downgrade after a timeout or an unsupported response.
func (c *Client) UseStableMutations(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var raw json.RawMessage
	if err := c.request(ctx, "GET", "stable-mutations", nil, &raw); err != nil {
		return err
	}
	if string(raw) != `{"stableMutations":1}` {
		return ErrUpstream
	}
	c.combinedQueue = true
	return nil
}

// SendQueued is for the exclusive writer's independently durable FIFO. The
// caller binds the queue to this workspace and verifies the file size, inode
// and write permission under that same hold before staging a complete image.
// It must retain the head on EVERY error, and durably retire it before
// submitting another mutation or releasing the hold. No new ID is generated.
func (c *Client) SendQueued(ctx context.Context, m drive.Mutation) error {
	if !validQueued(m) {
		return os.ErrInvalid
	}
	return c.sendVerifiedMutation(ctx, m)
}

// Caller validates the operation grammar and retains the exact durable frame.
func (c *Client) sendVerifiedMutation(ctx context.Context, m drive.Mutation) error {
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.Held() || c.hold == "" {
		return ErrConflict
	}
	if state, err := c.queueState(); err != nil || state != "idle" {
		return ErrJournal
	}
	// An exact retry returns the original receipt, even if the server has
	// since advanced. A newer barrier cannot establish the required fsync.
	var raw json.RawMessage
	route := "mutations"
	if c.combinedQueue {
		route = "stable-mutations"
	}
	if err := c.request(context.WithValue(ctx, acceptedKey{}, true), "POST", route, body, &raw); err != nil {
		return err
	}
	sum := sha256.Sum256(body)
	rev := m.ExpectedRevision + 1
	receipt := drive.Receipt{ID: m.ID, Revision: rev, Digest: hex.EncodeToString(sum[:])}
	want, err := json.Marshal(receipt)
	if c.combinedQueue {
		want, err = json.Marshal(drive.StableReceipt{Receipt: receipt, Stable: true})
	}
	if err != nil || !bytes.Equal(raw, want) || !c.Held() {
		c.holdFault.Store(true)
		return ErrUpstream
	}
	if !c.combinedQueue {
		target := strconv.FormatUint(rev, 10)
		if err := c.request(ctx, "GET", "stable?revision="+target, nil, &raw); err != nil {
			return err
		}
		// Require the canonical evidence of this server version, rejecting
		// duplicate keys, a partial scope, or an ambiguous acknowledgement.
		if string(raw) != `{"revision":`+target+`,"stable":true}` || !c.Held() {
			c.holdFault.Store(true)
			return ErrUpstream
		}
	}
	if state, err := c.queueState(); err != nil || state != "idle" {
		c.holdFault.Store(true)
		return ErrJournal
	}
	return nil
}

func validQueued(m drive.Mutation) bool {
	if m.ExpectedRevision == ^uint64(0) || len(m.ID) != 32 || strings.ToLower(m.ID) != m.ID ||
		len(m.Ops) == 0 || len(m.Ops) > SmallWriteFiles {
		return false
	}
	if _, err := hex.DecodeString(m.ID); err != nil {
		return false
	}
	seen := make(map[string]bool, len(m.Ops))
	total := 0
	for _, op := range m.Ops {
		p := op.Path
		if op.Kind != "write" || op.Offset != 0 || len(op.Data) == 0 || len(op.Data) > 1<<20 ||
			op.To != "" || op.Target != "" || op.Key != "" || op.Size != 0 || op.Mode != 0 ||
			op.SetMode != nil || op.AccessedNs != nil || op.SetMtime != nil || op.ModifiedNs != 0 || op.CreateVerifier != nil ||
			seen[p] || p == "/" || len(p) > 4096 || !utf8.ValidString(p) || !path.IsAbs(p) ||
			path.Clean(p) != p || strings.ContainsRune(p, 0) {
			return false
		}
		for _, part := range strings.Split(p, "/") {
			if len(part) > 255 {
				return false
			}
		}
		total += len(op.Data)
		if total > drive.MaxRange {
			return false
		}
		seen[p] = true
	}
	return true
}

// The standalone FIFO syncs its own data and cursor. A queued POST does
// not publish into the bridge journal. Recheck its exact locked idle inode
// and full record, retaining its prior directory barrier only when the
// same process staged and synced that publication. Recovery, FIFO, COMMIT,
// and whole-store sync boundaries are unchanged.
func (c *Client) queueState() (string, error) {
	j := c.journal
	if c.combinedQueue && c.Held() && j != nil && j.current.State == "idle" && j.syncedIdle != nil {
		return c.checkPublication(false, j.syncedIdle)
	}
	return c.verifiedState()
}
