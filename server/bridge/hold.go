package bridge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"volumi.local/server/drive"
)

// A hold belongs to one helper, acquired before dispatch and released only
// after all RPC workers drain. No secret on disk or in argv. A killed helper
// leaves the test store fenced, never subject to time-based takeover.
func (c *Client) AcquireHold(ctx context.Context) (uint64, error) {
	if c.hold != "" || (c.journal != nil && c.journal.durable) {
		return 0, ErrConflict
	}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return 0, err
	}
	c.hold = hex.EncodeToString(key[:])
	var ack struct {
		Held     bool
		Revision *uint64
	}
	if err := c.request(ctx, "POST", "hold", nil, &ack); err != nil {
		return 0, err
	}
	if !ack.Held || ack.Revision == nil {
		return 0, ErrUpstream
	}
	c.held = true
	return *ack.Revision, nil
}
func (c *Client) ReleaseHold(ctx context.Context) error {
	if !c.held || (c.journal != nil && c.journal.durable) {
		return ErrConflict
	}
	c.held = false
	var ack struct{ Released bool }
	if err := c.request(ctx, "POST", "release", nil, &ack); err != nil {
		return err
	}
	if !ack.Released {
		return ErrUpstream
	}
	// Leave the spent header on this client, so accidental reuse fails closed.
	return nil
}
func (c *Client) Held() bool { return c.held && !c.holdFault.Load() }
func (c *Client) HeldPost(rev uint64) (drive.Entry, drive.Status) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.Held() || c.postCapacity.Revision != rev {
		return drive.Entry{}, drive.Status{}
	}
	return c.postParent, c.postCapacity
}

// Called only with an entry resolved under the current exclusive hold.
// Reuse exact immutable range keys. No cache path for write acknowledgement.
func (c *Client) HeldRange(e drive.Entry, off uint64, count uint32) ([]byte, bool) {
	if !c.Held() || e.Mode&0400 == 0 || count > 1<<20 || off >= uint64(e.Size) {
		return nil, false
	}
	n := min(int64(count), e.Size-int64(off))
	k, ok := keyFor(e, int64(off), int(n))
	if !ok {
		return nil, false
	}
	// Direct exact-key access. Do not treat a local probe as a remote miss.
	q := &c.cache
	q.mu.Lock()
	el := q.index[k]
	if el == nil {
		q.mu.Unlock()
		return nil, false
	}
	q.lru.MoveToFront(el)
	data := el.Value.(cleanRange).data
	q.mu.Unlock()
	return q.hit(data), true
}

// The on-disk hold never expires. Separately bound helper-only reads to
// one second since the start of a successful authenticated request. This
// cannot revoke bytes already present in the kernel's cache.
var holdClock = time.Now()

func (c *Client) CheckHold(ctx context.Context, revision uint64) bool {
	if !c.Held() {
		return false
	}
	if time.Since(holdClock)-time.Duration(c.lastValidated.Load()) < time.Second {
		return true
	}
	rev, err := c.Revision(ctx)
	return err == nil && rev == revision && time.Since(holdClock)-time.Duration(c.lastValidated.Load()) < time.Second
}

// RememberHeldContent admits a complete small write only after the journal
// resolved the receipt and the exact server post-image agrees byte for byte
// by size and SHA-256. The cache owns a copy and never acknowledges a write.
func (c *Client) RememberHeldContent(e drive.Entry, data []byte) bool {
	if !c.Held() || e.Mode&0400 == 0 || len(data) == 0 || len(data) > SmallWriteItem || int64(len(data)) != e.Size {
		return false
	}
	key, ok := keyFor(e, 0, len(data))
	if !ok || sha256.Sum256(data) != key.digest {
		return false
	}
	c.cache.put(key, data)
	return true
}

// A timestamp change advances the server version even when content is
// identical. Transfer only a complete, previously verified immutable range
// to the new authoritative key, without duplicating its payload.
func (c *Client) RebindHeldContent(before, after drive.Entry) bool {
	return c.Held() && after.Size <= SmallWriteItem && c.cache.rebindComplete(before, after)
}

// RebindAcknowledgedContent keeps the clean hint across a successful SETATTR.
// A non-held client always needs a new authoritative read before reuse.
func (c *Client) RebindAcknowledgedContent(revision uint64, before, after drive.Entry) bool {
	return !c.held && before.Version <= revision && after.Version == revision+1 &&
		before.Path == after.Path && after.Size <= 1<<20 && c.cache.rebindComplete(before, after)
}

func (q *cleanCache) rebindComplete(before, after drive.Entry) bool {
	if before.Inode != after.Inode || before.Version >= after.Version || before.Size != after.Size || before.Hash != after.Hash || before.Mode&after.Mode&0400 == 0 || after.Size <= 0 {
		return false
	}
	old, ok := keyFor(before, 0, int(before.Size))
	if !ok {
		return false
	}
	key, ok := keyFor(after, 0, int(after.Size))
	if !ok {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	el := q.index[old]
	if el == nil || q.index[key] != nil {
		return false
	}
	value := el.Value.(cleanRange)
	if sha256.Sum256(value.data) != key.digest {
		return false
	}
	delete(q.index, old)
	value.key = key
	el.Value = value
	q.index[key] = el
	q.lru.MoveToFront(el)
	return true
}
