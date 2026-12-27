package nfs3

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync/atomic"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// The caller owns the locked FIFO and the durable exclusive writer ticket.
// No local reply for stable requests or namespace changes. Keep this mode
// opt-in until the Darwin crash, recovery and workload gates pass.
type WriteQueue interface {
	Append(drive.Mutation) error
	Head() (drive.Mutation, bool, error)
	Ack(string) error
	Bytes() int64
}
type localImage struct {
	entry drive.Entry
	data  []byte
}
type writeBehind struct {
	queue        WriteQueue
	images       map[uint64]localImage
	tail         chan struct{}
	failed       atomic.Bool
	revision     uint64
	count, bytes int
}

const maxOverlayBytes = 8 << 20
const maxOutstanding = 32

func ReplayWrites(ctx context.Context, c *bridge.Client, q WriteQueue) error {
	for {
		m, ok, err := q.Head()
		if err != nil {
			return err
		}
		if !ok {
			if q.Bytes() != 0 {
				return bridge.ErrJournal
			}
			return nil
		}
		if err = c.SendQueued(ctx, m); err != nil {
			return err
		}
		if err = q.Ack(m.ID); err != nil {
			return err
		}
	}
}

func (b *DriveBackend) EnableLocalWrites(q WriteQueue) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.local != nil || !b.client.Held() || q == nil || q.Bytes() != 0 || !b.view.active {
		return bridge.ErrJournal
	}
	if _, ok, err := q.Head(); err != nil || ok {
		return bridge.ErrJournal
	}
	b.local = &writeBehind{queue: q, images: map[uint64]localImage{}}
	return nil
}

// One chain of bounded uploads, independent of the caller's RPC deadline.
// There can never be two remote publishers, even across an Ack failure.
func (b *DriveBackend) enqueue(ops []drive.Operation, entries []drive.Entry) uint32 {
	w := b.local
	if w.failed.Load() || !b.client.HoldFresh() {
		return 5
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return 5
	}
	rev := w.revision
	if w.count == 0 {
		rev = b.view.revision
	}
	m := drive.Mutation{ID: hex.EncodeToString(nonce[:]), ExpectedRevision: rev, Ops: ops}
	if err := w.queue.Append(m); err != nil {
		w.failed.Store(true)
		return 5
	}
	w.count++
	w.revision = rev + 1
	for i, e := range entries {
		buf := bytes.Clone(ops[i].Data)
		sum := sha256.Sum256(buf)
		e.Hash = hex.EncodeToString(sum[:])
		e.Size = int64(len(buf))
		e.Version = w.revision
		e.ModifiedNs = time.Now().UnixNano()
		e.ChangedNs = e.ModifiedNs
		w.images[e.Inode] = localImage{e, buf}
		w.bytes += len(buf)
	}
	prev := w.tail
	done := make(chan struct{})
	w.tail = done
	go func(id string) {
		defer close(done)
		if prev != nil {
			<-prev
		}
		if w.failed.Load() {
			return
		}
		head, ok, err := w.queue.Head()
		if err != nil || !ok || head.ID != id {
			w.failed.Store(true)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if b.client.SendQueued(ctx, head) != nil || w.queue.Ack(id) != nil {
			w.failed.Store(true)
		}
	}(m.ID)
	return 0
}

// Only complete regular-file replacements. A short overwrite must retain
// the old tail and follows the synchronous path. No special grant, link
// alias or unverified handle may be promoted to asynchronous acceptance.
func (b *DriveBackend) localBatch(writes []pendingWrite) (uint32, bool) {
	w := b.local
	if w == nil || b.fence != 0 || !b.view.active || !b.client.HoldFresh() || w.count >= maxOutstanding || len(writes) > bridge.SmallWriteFiles {
		return 0, false
	}
	seen := map[uint64]bool{}
	var ops []drive.Operation
	var entries []drive.Entry
	n := 0
	for _, write := range writes {
		id := b.handles[string(write.handle)]
		_, grant := b.initial[id]
		n += len(write.data)
		if seen[id] || id < 3 || grant || len(b.aliases[id]) != 1 || b.keys[id] != string(write.handle) || write.offset != 0 || len(write.data) == 0 || len(write.data) > 1<<20 || n > drive.MaxRange || w.bytes+n > maxOverlayBytes {
			return 0, false
		}
		seen[id] = true
		for p := range b.aliases[id] {
			image, ok := w.images[id]
			e := image.entry
			if !ok {
				e, ok = b.view.fetch(p, id)
			}
			if !ok || e.Path != p || b.paths[p] != id || e.Kind != "file" || e.Links != 1 || e.Mode&0200 == 0 || e.Size > int64(len(write.data)) {
				return 0, false
			}
			ops = append(ops, drive.Operation{Kind: "write", Path: p, Data: write.data})
			entries = append(entries, e)
		}
	}
	return b.enqueue(ops, entries), true
}

func (b *DriveBackend) localCall(ctx context.Context, r Request) (Result, uint32, bool) {
	w := b.local
	if w == nil {
		return Result{}, 0, false
	}
	if ctx.Err() != nil || w.failed.Load() || !b.client.Held() {
		return Result{}, 5, true
	}
	if r.Proc == 7 && r.Stability == 0 && int(r.Count) == len(r.Data) {
		if status, ok := b.localBatch([]pendingWrite{{handle: r.Handle, offset: r.Offset, data: r.Data}}); ok {
			// WCC is optional. Never represent provisional timestamps as server facts.
			return Result{}, status, true
		}
	}
	if w.count == 0 {
		return Result{}, 0, false
	}
	if image, ok := w.images[b.handles[string(r.Handle)]]; ok && b.client.HoldFresh() {
		e := image.entry
		if r.Proc == 1 {
			return Result{Entry: cloneAttributes(e)}, 0, true
		}
		if r.Proc == 6 && r.Count <= 1<<20 {
			if e.Mode&0400 == 0 {
				return Result{}, 13, true
			}
			start := min(r.Offset, uint64(len(image.data)))
			end := min(start+uint64(r.Count), uint64(len(image.data)))
			return Result{Entry: cloneAttributes(e), Data: bytes.Clone(image.data[start:end]), EOF: end == uint64(len(image.data))}, 0, true
		}
	}
	if err := b.drainLocked(ctx); err != nil {
		return Result{}, 5, true
	}
	return Result{}, 0, false
}

// Before crossing a metadata, stable-write or COMMIT boundary, invalidate
// every provisional inode. The normal path still verifies the server barrier.
func (b *DriveBackend) drainLocked(ctx context.Context) error {
	w := b.local
	if w == nil {
		return nil
	}
	if w.tail != nil {
		select {
		case <-w.tail:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if w.failed.Load() || w.queue.Bytes() != 0 || !b.client.Held() {
		return bridge.ErrPending
	}
	if w.count == 0 {
		return nil
	}
	v := &b.view
	index := v.snapshotIndex(v.revision)
	names := v.snapshotNames()
	for _, im := range w.images {
		index.forget(im.entry.Path)
	}
	v.reset()
	if !v.begin(v.epoch+1, w.revision) {
		w.failed.Store(true)
		return errors.New("invalid write queue revision")
	}
	// The exclusive writer changed only these regular files, never membership.
	v.sessionIndex = index.sessionIndex
	names.revision = w.revision
	v.names = names
	b.lastEntry = drive.Entry{}
	b.lastRevision = 0
	clear(w.images)
	w.count = 0
	w.bytes = 0
	w.tail = nil
	return nil
}
func (b *DriveBackend) Drain(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.drainLocked(ctx)
}

// QueueIdle is an instantaneous observation for a quiesced test writer.
// A busy backend or pending asynchronous worker is never reported idle.
// Caller must still verify a whole-store barrier and recheck after detach.
func (b *DriveBackend) QueueIdle() bool {
	if !b.mu.TryLock() {
		return false
	}
	defer b.mu.Unlock()
	w := b.local
	if w == nil {
		return b.fence == 0 && b.client.MetadataIdle()
	}
	if !b.client.Held() || w.failed.Load() {
		return false
	}
	if w.tail != nil {
		select {
		case <-w.tail:
		default:
			return false
		}
	}
	if w.failed.Load() || w.queue.Bytes() != 0 {
		return false
	}
	if _, ok, err := w.queue.Head(); err != nil || ok {
		return false
	}
	state, err := b.client.VerifiedState()
	return err == nil && state == "idle" && b.client.Held()
}
