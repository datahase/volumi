package nfs3

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

type smallDispatch struct {
	backend                            *DriveBackend
	verifier                           [8]byte
	refused                            *refusals
	batches, records, accepted, failed uint64
}

// EnableSmallFiles is for the writable, held service only, before Serve.
// No buffering delay or cross-connection coordination is introduced.
func (s *RPC) EnableSmallFiles(b *DriveBackend, svc *Service) {
	if b == nil || b.client.Client == nil || !b.client.Held() || svc.Verifier == [8]byte{} ||
		!bytes.Equal(s.root, []byte(b.keys[b.handles[string(s.root)]])) {
		return
	}
	s.batchWrites = true
	b.warmSmall = true
	s.small = &smallDispatch{backend: b, verifier: svc.Verifier, refused: &svc.refused}
}

// SmallFileStats counts grouped attempts, original records, acknowledged
// payload bytes and failed records. Excludes ordinary WRITE and RPC replays.
func (s *RPC) SmallFileStats() (batches, records, accepted, failed uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.small; d != nil {
		return d.batches, d.records, d.accepted, d.failed
	}
	return
}

// Under RPC.mu. A nil result means no attempted publication or consumed bytes.
func (s *RPC) trySmall(ctx context.Context, first pendingWrite, buffered []byte, in *bufio.Reader) [][]byte {
	if len(first.data) > bridge.SmallWriteItem {
		return nil
	}
	writes := []pendingWrite{first}
	total, used := len(first.data), 0
	ids := map[uint32]bool{first.xid: true}
	handles := map[string]bool{string(first.handle): true}
	// Each success has 24 RPC bytes, status, two absent WCC flags, count,
	// stability and verifier. A failure has no count, stability or verifier.
	const maxReply = 52
	for len(writes) < bridge.SmallWriteFiles && len(buffered) >= 4 && len(s.seen)+len(writes) < rpcMaxCalls && s.retained+maxReply*len(writes) <= rpcBudget-rpcLimit {
		mark := binary.BigEndian.Uint32(buffered)
		n := int(mark & 0x7fffffff)
		if mark>>31 == 0 || n > len(buffered)-4 {
			break
		}
		next, ok := s.parseWrite(buffered[4 : 4+n])
		if !ok || ids[next.xid] || handles[string(next.handle)] || !bytes.Equal(next.credential, first.credential) ||
			len(next.data) > bridge.SmallWriteItem || total+len(next.data) > bridge.SmallWriteTotal {
			break
		}
		if s.known(next.xid) {
			break
		}
		ids[next.xid] = true
		handles[string(next.handle)] = true
		writes = append(writes, next)
		total += len(next.data)
		used += 4 + n
		buffered = buffered[4+n:]
	}
	if len(writes) < 2 {
		return nil
	}
	d := s.small
	status, attempted, synced := d.backend.writeSmall(ctx, writes)
	if !attempted {
		return nil
	}
	d.batches++
	d.records += uint64(len(writes))
	if status == 0 {
		d.accepted += uint64(total)
	} else {
		d.failed += uint64(len(writes))
	}
	replies := make([][]byte, 0, len(writes))
	for _, w := range writes {
		d.refused.note(w.handle, status != 0 && status != jukebox)
		reply := rpcWords(w.xid, 1, 0, 0, 0, 0, status, 0, 0)
		if status == 0 {
			var committed uint32
			if synced {
				committed = 2
			}
			reply = append(reply, rpcWords(uint32(len(w.data)), committed)...)
			reply = append(reply, d.verifier[:]...)
		}
		replies = append(replies, reply)
		s.keep(w.xid, rpcRecord{sha256.Sum256(w.record), reply})
	}
	in.Discard(used)
	return replies
}

// synced means that the server has the writes on its disk.
func (b *DriveBackend) writeSmall(ctx context.Context, writes []pendingWrite) (status uint32, attempted, synced bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.local != nil {
		if ctx.Err() != nil {
			return 5, true, false
		}
		status, attempted = b.localBatch(writes)
		return status, attempted, false
	}
	v := &b.view
	if !v.active || b.fence != 0 || ctx.Err() != nil {
		return 0, false, false
	}
	if !b.client.CheckHold(ctx, v.revision) {
		v.reset()
		return 0, false, false
	}
	prior := make([]drive.Entry, 0, len(writes))
	ops := make([]drive.Operation, 0, len(writes))
	seen := make(map[uint64]bool, len(writes))
	total := 0
	for _, w := range writes {
		id := b.handles[string(w.handle)]
		_, grant := b.initial[id]
		if id < 2 || grant || seen[id] || b.keys[id] != string(w.handle) || len(b.aliases[id]) != 1 {
			return 0, false, false
		}
		for p := range b.aliases[id] {
			e, ok := v.fetch(p, id)
			if !ok || e.Path != p || b.paths[p] != id || e.Kind != "file" || e.Mode&0200 == 0 || e.Links != 1 || e.Version > v.revision {
				return 0, false, false
			}
			prior = append(prior, e)
			ops = append(ops, drive.Operation{Kind: "write", Path: p, Data: w.data, Offset: int64(w.offset)})
		}
		seen[id] = true
		total += len(w.data)
	}
	rev, names, priorIndex := v.revision, v.snapshotNames(), v.snapshotIndex(v.revision)
	v.reset()
	b.lastEntry, b.lastRevision = drive.Entry{}, 0
	posts, err := b.client.ApplySmallWrites(ctx, rev, ops)
	if err != nil {
		status = uncertain(err)
		b.room.result(status, 7, 0)
		return status, true, false
	}
	b.room.spend(len(ops), total)
	synced = b.client.ReceiptSynced()
	// Writes do not change namespace membership. No changed inode, cached
	// capacity, or speculative post attribute can cross this revision.
	if !b.client.Held() {
		return 0, true, synced
	}
	for i, e := range posts {
		old := prior[i]
		if e.Inode != old.Inode || e.Mode != old.Mode || e.Size != max(old.Size, ops[i].Offset+int64(len(ops[i].Data))) {
			posts = nil
			break
		}
	}
	if v.begin(v.epoch+1, rev+1) {
		v.restoreNames(names)
		// All inputs were verified single-link files.
		for _, op := range ops {
			priorIndex.forget(op.Path)
		}
		v.restoreIndex(priorIndex)
		b.commits.CarriedAttributes += uint64(len(v.entries))
		for i, e := range posts {
			v.save(e)
			if b.warmSmall && v.active && ops[i].Offset == 0 && b.client.RememberHeldContent(e, ops[i].Data) {
				b.commits.VerifiedSmallWrites++
			}
		}
	}
	return 0, true, synced
}
