package bridge

import (
	"context"
	"encoding/hex"
	"errors"
)

// OpenExclusive opens a strict journal as the only writer of the workspace, so
// names and attributes can be answered from memory. Every change still goes to
// the server first. A later helper with the same journal continues the hold of
// one that died. CloseExclusive gives it back.
func OpenExclusive(ctx context.Context, connect func() (*Client, error), dir string) (*Client, error) {
	c, err := connect()
	if err != nil {
		return nil, err
	}
	again := false
	if err = c.OpenDurable(ctx, dir); err == nil {
		again, err = c.finishRelease(ctx, dir)
	}
	if again {
		// A client that released a hold cannot take another one.
		if err = errors.Join(err, c.Close()); err != nil {
			return nil, err
		}
		if c, err = connect(); err != nil {
			return nil, err
		}
		err = c.OpenDurable(ctx, dir)
	}
	if err == nil {
		_, err = c.AcquireDurableHold(ctx, dir)
	}
	if err == nil {
		// Same request at the same revision only, and nobody else could write.
		err = c.Reconcile(ctx, true)
	}
	if err != nil {
		return nil, errors.Join(err, c.Close())
	}
	return c, nil
}

// finishRelease completes a release whose answer was lost.
func (c *Client) finishRelease(ctx context.Context, dir string) (bool, error) {
	c.mu.Lock()
	t, err := c.loadTicket(dir)
	c.mu.Unlock()
	if err != nil || t.phase != holdReleasing {
		return false, err
	}
	if err = c.ReleaseDurableHold(ctx, dir); err == nil {
		return true, nil
	}
	// Only the holder can release, so a server that refuses our key has done it.
	// Whether we may hold again is then for the server to decide.
	c.mu.Lock()
	defer c.mu.Unlock()
	if refused := c.refusesKey(ctx, hex.EncodeToString(c.ticketMAC(t, 0))); refused != nil {
		return true, errors.Join(err, refused)
	}
	t.phase = holdReleased
	return true, c.publishTicket(dir, t)
}
