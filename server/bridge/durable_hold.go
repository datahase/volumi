package bridge

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
)

// This receipt is private to an exclusively locked bridge journal. The
// random nonce is public material. Only the original device credential can
// recompute the hold header. Never persist that header or the device token.
type holdTicket struct {
	phase byte
	nonce [32]byte
}

const (
	holdClaim byte = 1 + iota
	holdActive
	holdReleasing
	holdReleased
	holdFile   = "writer-hold"
	originFile = "writer-origin"
)

// ErrMoved needs an explicit decision by the owner, never an automatic retry.
var ErrMoved = errors.New("server address or certificate differs from the one that owns this journal")

// Separate domains for ticket authentication and the wire secret. Bind to
// the specific directory as well as the endpoint (including the pinned leaf),
// so a copied ticket cannot create two helpers with the same writer identity.
func (c *Client) ticketMAC(t holdTicket, phase byte) []byte {
	h := hmac.New(sha256.New, []byte(c.token))
	identity := c.journalEndpoint
	if c.origin != "" {
		identity = c.origin
	}
	fmt.Fprintf(h, "volumi-hold-v1:%q:%q:%q:", c.workspace, identity, c.journal.directory.Name())
	h.Write([]byte{phase})
	h.Write(t.nonce[:])
	return h.Sum(nil)
}

func (c *Client) checkHoldDir(dir string) error {
	if c.journal == nil || c.journal.directory.Name() != dir || validateLocation(dir) != nil {
		return ErrJournal
	}
	locked, err := c.journal.directory.Stat()
	if err != nil || !owned(locked) {
		return ErrJournal
	}
	actual, err := os.Lstat(dir)
	if err != nil || !os.SameFile(locked, actual) {
		return ErrJournal
	}
	return nil
}

func (c *Client) loadTicket(dir string) (holdTicket, error) {
	var t holdTicket
	if err := c.checkHoldDir(dir); err != nil {
		return t, err
	}
	f, err := os.OpenFile(filepath.Join(dir, holdFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return t, ErrJournal
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !owned(info) {
		return t, ErrJournal
	}
	const size = 1 + 32 + sha256.Size
	raw, err := io.ReadAll(io.LimitReader(f, size+1))
	if err != nil || len(raw) != size || raw[0] < holdClaim || raw[0] > holdReleased {
		return t, ErrJournal
	}
	t.phase = raw[0]
	copy(t.nonce[:], raw[1:33])
	if !hmac.Equal(raw[33:], c.ticketMAC(t, t.phase)) {
		return holdTicket{}, ErrJournal
	}
	return t, nil
}

// A failed write/sync never authorizes a subsequent remote transition.
// An orphan staging file contains no credentials and is never replayed.
func (c *Client) publishTicket(dir string, t holdTicket) error {
	if err := c.checkHoldDir(dir); err != nil {
		return err
	}
	raw := append([]byte{t.phase}, t.nonce[:]...)
	raw = append(raw, c.ticketMAC(t, t.phase)...)
	if err := c.publishPrivate(dir, holdFile, raw); err != nil {
		return err
	}
	loaded, err := c.loadTicket(dir)
	if err != nil || loaded != t {
		return ErrJournal
	}
	return nil
}

func (c *Client) publishPrivate(dir, name string, raw []byte) error {
	f, err := os.CreateTemp(dir, ".hold-stage-")
	if err != nil {
		return errors.Join(ErrJournal, err)
	}
	n, err := f.Write(raw)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil || n != len(raw) {
		return errors.Join(ErrJournal, err)
	}
	if err = c.checkHoldDir(dir); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		return errors.Join(ErrJournal, err)
	}
	if err = c.journal.directory.Sync(); err != nil {
		return errors.Join(ErrJournal, err)
	}
	return nil
}

// bindOrigin records the endpoint and pinned leaf that the writer key was
// first derived from. The key then survives a server returning on another
// port or with a renewed certificate, but only when the caller says the
// server moved. The record holds no secret and an edited one cannot
// authenticate the ticket. The new server must still prove it has this hold.
func (c *Client) bindOrigin(dir string, moved bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkHoldDir(dir); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, originFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		// A ticket from before this record must match the current endpoint.
		if _, err := c.loadTicket(dir); err != nil {
			return err
		}
		return c.publishPrivate(dir, originFile, []byte(c.journalEndpoint))
	}
	if err != nil {
		return ErrJournal
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !owned(info) {
		return ErrJournal
	}
	raw, err := io.ReadAll(io.LimitReader(f, 513))
	if err != nil || len(raw) == 0 || len(raw) > 512 {
		return ErrJournal
	}
	if string(raw) != c.journalEndpoint && !moved {
		return ErrMoved
	}
	c.origin = string(raw)
	return nil
}

// resumeHold clears a transport fault only after the server again proves this
// exact writer still owns the workspace: a wrong key is refused and ours is
// not. Never reacquires. The caller must still account for the revision.
func (c *Client) resumeHold(ctx context.Context, dir string) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.journal == nil {
		return 0, ErrConflict
	}
	if state, err := c.verifiedState(); err != nil || state != "idle" {
		return 0, ErrJournal
	}
	return c.proveHold(ctx, dir)
}

func (c *Client) proveHold(ctx context.Context, dir string) (uint64, error) {
	if c.journal == nil || !c.journal.durable || !c.held || c.hold == "" {
		return 0, ErrConflict
	}
	t, err := c.loadTicket(dir)
	if err != nil || t.phase != holdActive || hex.EncodeToString(c.ticketMAC(t, 0)) != c.hold {
		return 0, ErrJournal
	}
	if err := c.checkWriterFence(ctx); err != nil {
		return 0, err
	}
	revision, err := c.Revision(ctx)
	if err != nil {
		return 0, err
	}
	c.holdFault.Store(false)
	return revision, nil
}

// Read-only capability check. The current gateway must reject a mismatched
// writer header even on GET. Never enable local admission on a legacy server
// which ignores the header. No bearer or key is returned in errors.
func (c *Client) checkWriterFence(ctx context.Context) error {
	key := sha256.Sum256([]byte(c.hold))
	return c.refusesKey(ctx, hex.EncodeToString(key[:]))
}

func (c *Client) refusesKey(ctx context.Context, key string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+"/v1/status", nil)
	if err != nil {
		return ErrUpstream
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-Volumi-Workspace", c.workspace)
	req.Header.Set("X-Volumi-Hold", key)
	r, err := c.http.Do(req)
	if err != nil {
		return ErrUnreachable
	}
	defer r.Body.Close()
	if unavailable(r.StatusCode) {
		return ErrUnreachable
	}
	if r.StatusCode != http.StatusConflict {
		return ErrUpstream
	}
	return nil
}

// RequireActiveTicket runs before acquisition when the FIFO contains an
// acknowledged local write. Never create a replacement owner for that queue.
func (c *Client) RequireActiveTicket(dir string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.journal == nil || !c.journal.durable || c.journal.frozen {
		return ErrJournal
	}
	t, err := c.loadTicket(dir)
	if err != nil || t.phase != holdActive {
		return ErrJournal
	}
	c.journal.requiredTicket = &t
	return nil
}

// AcquireDurableHold runs before dispatch, using a fresh Client whose
// OpenDurable acquired dir. A pending record can resume an active
// ticket only. Never replay a queued write until this method succeeds.
// On any failure, discard this Client and retain the journal for recovery.
func (c *Client) AcquireDurableHold(ctx context.Context, dir string) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.journal == nil || !c.journal.durable || c.hold != "" || c.held || c.holdFault.Load() {
		return 0, ErrConflict
	}
	state, err := c.verifiedState()
	if err != nil {
		return 0, err
	}
	t, err := c.loadTicket(dir)
	if err != nil {
		return 0, err
	}
	if want := c.journal.requiredTicket; want != nil && *want != t {
		return 0, ErrJournal
	}
	if state != "idle" && (state != "pending" || t.phase != holdActive) {
		return 0, ErrPending
	}
	if t.phase == holdReleasing {
		return 0, ErrPending
	}
	if t.phase == 0 || t.phase == holdReleased {
		if _, err := rand.Read(t.nonce[:]); err != nil {
			return 0, err
		}
		t.phase = holdClaim
		if err = c.publishTicket(dir, t); err != nil {
			return 0, err
		}
	}
	c.hold = hex.EncodeToString(c.ticketMAC(t, 0))
	if err = c.checkWriterFence(ctx); err != nil {
		return 0, err
	}
	var claimed *uint64
	if t.phase == holdClaim {
		var raw json.RawMessage
		if err = c.request(ctx, "POST", "hold", nil, &raw); err != nil {
			return 0, err
		}
		var ack struct {
			Held     bool    `json:"held"`
			Revision *uint64 `json:"revision"`
		}
		if json.Unmarshal(raw, &ack) != nil || !ack.Held || ack.Revision == nil {
			return 0, ErrUpstream
		}
		canonical, err := json.Marshal(ack)
		if err != nil || !bytes.Equal(raw, canonical) {
			return 0, ErrUpstream
		}
		claimed = ack.Revision
	}
	// A prior active hold must still exist. POST /hold instead of this
	// authenticated GET could silently reacquire a previously lost fence.
	revision, err := c.Revision(ctx)
	if err != nil || (claimed != nil && revision != *claimed) {
		return 0, errors.Join(ErrConflict, err)
	}
	current, err := c.loadTicket(dir)
	if err != nil || current != t {
		return 0, ErrJournal
	}
	if t.phase == holdClaim {
		t.phase = holdActive
		if err := c.publishTicket(dir, t); err != nil {
			return 0, err
		}
	}
	c.journal.authorized = true
	c.held = true
	return revision, nil
}

// ReleaseDurableHold requires the caller to stop dispatch and drain its
// local queue first. A lost release reply leaves a terminal releasing ticket:
// a fresh client may retry release only while this same key still owns the
// store. A 409 never authorizes takeover or a new acquisition.
func (c *Client) ReleaseDurableHold(ctx context.Context, dir string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.journal == nil || !c.journal.durable {
		return ErrJournal
	}
	state, err := c.verifiedState()
	if err != nil {
		return err
	}
	if state != "idle" {
		return ErrPending
	}
	t, err := c.loadTicket(dir)
	if err != nil {
		return err
	}
	key := hex.EncodeToString(c.ticketMAC(t, 0))
	switch t.phase {
	case holdActive:
		if !c.held || c.hold != key {
			return ErrConflict
		}
	case holdReleasing:
		if c.hold != "" || c.held {
			return ErrConflict
		}
		c.hold = key
	default:
		return ErrConflict
	}
	rev, err := c.Revision(ctx)
	if err != nil {
		return err
	}
	if err := c.syncRevision(ctx, rev); err != nil {
		return err
	}
	current, err := c.loadTicket(dir)
	if err != nil || current != t {
		return ErrJournal
	}
	c.held = false
	c.journal.authorized = false
	if t.phase == holdActive {
		t.phase = holdReleasing
		if err := c.publishTicket(dir, t); err != nil {
			return err
		}
	}
	var raw json.RawMessage
	if err := c.request(ctx, "POST", "release", nil, &raw); err != nil {
		return err
	}
	if !bytes.Equal(raw, []byte(`{"released":true}`)) {
		return ErrUpstream
	}
	t.phase = holdReleased
	return c.publishTicket(dir, t)
}

// CheckQueueLocation prevents reopening a ticket with a missing spool.
// Caller holds the bridge directory lock for the entire FIFO lifetime.
func (c *Client) CheckQueueLocation(root, dir string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.journal == nil || !c.journal.durable || dir != filepath.Join(root, "pending-writes") {
		return ErrJournal
	}
	t, err := c.loadTicket(root)
	if err != nil {
		return err
	}
	if t.phase != 0 {
		for _, name := range []string{"state", "data"} {
			f, err := os.Lstat(filepath.Join(dir, name))
			if err != nil || !f.Mode().IsRegular() || !owned(f) {
				return ErrJournal
			}
		}
	}
	return nil
}
