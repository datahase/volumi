package nfs3

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"slices"

	"volumi.local/server/drive"
)

// EnableWriteBatching is only for the stable writable service and must be
// called before Serve. A combined dispatch has one journal outcome. Each
// constituent RPC retains its own exact replay record until the session ends.
func (s *RPC) EnableWriteBatching() { s.batchWrites = true }

// EnableContiguousWrites extends batching to byte zero only for this export's
// stable writable backend. Call before Serve. Ordinary EnableWriteBatching
// still excludes zero when no backend is available to check creation grants.
func (s *RPC) EnableContiguousWrites(b *DriveBackend) {
	if b == nil || b.client.Client == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.handles[string(s.root)]
	if id != 0 && b.keys[id] == string(s.root) && b.paths["/"] == id {
		s.contiguous = b
	}
}

// zeroBatchKey marks an internal dispatch, never an on-wire option. Even a
// session change between the preflight and Do cannot extend a one-shot grant.
type zeroBatchKey struct{}

func (b *DriveBackend) canBatchZero(handle []byte) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.names.Lock()
	defer b.names.Unlock()
	id := b.handles[string(handle)]
	_, grant := b.initial[id]
	return id != 0 && !grant && b.fence == 0
}

type pendingWrite struct {
	xid                              uint32
	offset                           uint64
	record, credential, handle, data []byte
}

// Strict subset of answerSession and Service.Call: only well-formed,
// authenticated, nonempty UNSTABLE writes. Both batching paths must
// separately rule out one-shot initialization grants at offset zero.
func (s *RPC) parseWrite(record []byte) (pendingWrite, bool) {
	w, d, ok := s.batchHeader(record, 7)
	if !ok {
		return w, false
	}
	r := reader3{b: d}
	w.handle = r.handle()
	w.offset = r.hyper()
	count := r.word()
	stability := r.word()
	w.data = r.opaque(maxTransfer)
	if r.err != 0 || len(r.b) != 0 || len(w.handle) != 32 || stability != 0 || count == 0 || len(w.data) != int(count) || w.offset > drive.MaxFile-uint64(count) {
		return w, false
	}
	return w, true
}
func (s *RPC) batchHeader(record []byte, proc uint32) (pendingWrite, rpcCursor, bool) {
	var w pendingWrite
	if len(record) < 40 || len(record) > rpcLimit || len(record)%4 != 0 {
		return w, nil, false
	}
	d := rpcCursor(record)
	w.xid, _ = d.word()
	for _, want := range [...]uint32{0, 2, rpcNFS, 3, proc, 1} {
		if got, ok := d.word(); !ok || got != want {
			return w, nil, false
		}
	}
	cred, ok := d.opaque(400)
	if !ok || !s.sys(cred, false) {
		return w, nil, false
	}
	w.credential = cred[4:] // auth stamp can vary
	vf, ok := d.word()
	verifier, valid := d.opaque(400)
	if !ok || !valid || vf != 0 || len(verifier) != 0 {
		return w, nil, false
	}
	w.record = record
	return w, d, true
}

// Peek only bytes already buffered. Never cross a fragmented frame, malformed
// request, changed identity/handle, replay, or a durability/ordering boundary.
// A nil result leaves the input untouched for normal RPC dispatch.
func (s *RPC) tryBatch(ctx context.Context, record []byte, in *bufio.Reader) [][]byte {
	if s.creates != nil && len(record) >= 24 && binary.BigEndian.Uint32(record[20:]) == 8 {
		return s.tryCreates(ctx, record, in)
	}
	first, ok := s.parseWrite(record)
	if !ok {
		return nil
	}
	buffered, err := in.Peek(in.Buffered())
	if err != nil {
		return nil
	}
	defer s.enter()()
	if !s.mounted || s.known(first.xid) {
		return nil
	}
	if s.small != nil {
		if replies := s.trySmall(ctx, first, buffered, in); replies != nil {
			return replies
		}
	}
	if first.offset == 0 && s.contiguous == nil {
		return nil
	}
	writes := []pendingWrite{first}
	total, used := len(first.data), 0
	ids := map[uint32]bool{first.xid: true}
	// Maximum accepted WRITE3 reply: 24 RPC + 4 status + 8 WCC flags +
	// 84 post-op attributes + 16 count, stability, verifier.
	const maxReply = 136
	for len(writes) < 32 && len(buffered) >= 4 && len(s.seen)+len(writes) < rpcMaxCalls && s.retained+maxReply*len(writes) <= rpcBudget-rpcLimit {
		mark := binary.BigEndian.Uint32(buffered)
		n := int(mark & 0x7fffffff)
		if mark>>31 == 0 || n > len(buffered)-4 {
			break
		}
		next, valid := s.parseWrite(buffered[4 : 4+n])
		if !valid || ids[next.xid] || !bytes.Equal(first.handle, next.handle) || !bytes.Equal(first.credential, next.credential) || next.offset != first.offset+uint64(total) || total+len(next.data) > maxTransfer {
			break
		}
		if s.known(next.xid) {
			break
		}
		ids[next.xid] = true
		writes = append(writes, next)
		total += len(next.data)
		used += 4 + n
		buffered = buffered[4+n:]
	}
	if len(writes) < 2 || ctx.Err() != nil {
		return nil
	}
	if first.offset == 0 {
		// Normal RPC dispatch is serialized by s.mu. On a grant, leave
		// everything buffered and let each original WRITE run separately.
		if !s.contiguous.canBatchZero(first.handle) {
			return nil
		}
		ctx = context.WithValue(ctx, zeroBatchKey{}, true)
	}
	var args writer3
	args.opaque(first.handle)
	args.hyper(first.offset)
	args.word(uint32(total))
	args.word(0)
	args.word(uint32(total))
	for _, w := range writes {
		args = append(args, w.data...)
	}
	for len(args)%4 != 0 {
		args = append(args, 0)
	}
	s.batchCount++
	s.batchedRecords += uint64(len(writes))
	body := s.call(ctx, 7, args)
	replies := make([][]byte, 0, len(writes))
	for _, w := range writes {
		reply := batchReply(w.xid, body, total, len(w.data))
		replies = append(replies, reply)
		s.keep(w.xid, rpcRecord{sha256.Sum256(w.record), reply})
	}
	// No intervening reader. Discard cannot block or fail after Peek above.
	in.Discard(used)
	return replies
}

func batchReply(xid uint32, body []byte, total, count int) []byte {
	fail := rpcWords(xid, 1, 0, 0, 0, 5)
	if len(body) < 12 || binary.BigEndian.Uint32(body[4:]) != 0 {
		return fail
	}
	status := binary.BigEndian.Uint32(body)
	post := binary.BigEndian.Uint32(body[8:])
	if status != 0 {
		if len(body) != 12 || post != 0 {
			return fail
		}
		return append(rpcWords(xid, 1, 0, 0, 0, 0), body...)
	}
	if !((post == 0 && len(body) == 28) || (post == 1 && len(body) == 112)) || binary.BigEndian.Uint32(body[len(body)-16:]) != uint32(total) || !slices.Contains([]uint32{0, 2}, binary.BigEndian.Uint32(body[len(body)-12:])) {
		return fail
	}
	reply := append(rpcWords(xid, 1, 0, 0, 0, 0), body...)
	binary.BigEndian.PutUint32(reply[len(reply)-16:], uint32(count))
	return reply
}

// WriteBatchStats reports dispatch attempts and original records grouped in
// those attempts, excluding single calls and cached retransmissions.
func (s *RPC) WriteBatchStats() (batches, records uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.batchCount, s.batchedRecords
}
