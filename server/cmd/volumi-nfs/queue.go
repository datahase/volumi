package main

import (
	"context"
	"errors"
	"path/filepath"

	"volumi.local/server/bridge"
	"volumi.local/server/nfs3"
	"volumi.local/server/writequeue"
)

// Only the matched, synthetic helper opts in. Keep one FIFO under the same
// locked directory as the authenticated writer ticket. No timer releases it.
func openQueue(ctx context.Context, c *bridge.Client, root, workspace string, replay bool) (*writequeue.Queue, error) {
	if err := c.OpenDurable(ctx, root); err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "pending-writes")
	// A missing FIFO is safe to initialize only before the first writer ticket.
	if err := c.CheckQueueLocation(root, dir); err != nil {
		return nil, err
	}
	q, err := writequeue.Open(dir, workspace, 32<<20)
	if err != nil {
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			q.Close()
		}
	}()
	state, err := c.VerifiedState()
	if err != nil {
		return nil, err
	}
	if q.Bytes() != 0 {
		if state != "idle" || !replay {
			return nil, bridge.ErrPending
		}
		if err = c.RequireActiveTicket(root); err != nil {
			return nil, err
		}
	}
	if state != "idle" && !replay {
		return nil, bridge.ErrPending
	}
	if err = c.UseStableMutations(ctx); err != nil {
		return nil, err
	}
	if _, err = c.AcquireDurableHold(ctx, root); err != nil {
		return nil, err
	}
	if err = c.Reconcile(ctx, false); err != nil {
		return nil, err
	}
	if err = nfs3.ReplayWrites(ctx, c, q); err != nil {
		return nil, err
	}
	ready = true
	return q, nil
}

func verifyQueue(q *writequeue.Queue) error {
	if _, ok, err := q.Head(); err != nil || ok || q.Bytes() != 0 {
		return errors.Join(bridge.ErrPending, err)
	}
	return nil
}
