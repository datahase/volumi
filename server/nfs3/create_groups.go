package nfs3

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"path"

	"volumi.local/server/drive"
)

func (s *RPC) EnableCreateGroups(b *DriveBackend) {
	if b != nil && b == s.contiguous && b.client.MetadataIdle() {
		s.creates = b
	}
}
func (s *RPC) CreateStats() (uint64, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.createGroups, s.createCalls
}

type exclusiveCall struct {
	pendingWrite
	name string
}

func (s *RPC) parseCreate(record []byte) (exclusiveCall, bool) {
	header, d, ok := s.batchHeader(record, 8)
	if !ok {
		return exclusiveCall{}, false
	}
	c := exclusiveCall{pendingWrite: header}
	r := reader3{b: d}
	c.handle = r.handle()
	c.name = r.name()
	if r.word() != 2 {
		return exclusiveCall{}, false
	}
	c.data = r.take(8)
	return c, r.err == 0 && len(r.b) == 0 && len(c.handle) == 32 && component(c.name)
}

// Take only complete independent RPCs already present on one connection.
// Never wait for a future call or cross a SETATTR, a barrier or a replay.
func (s *RPC) tryCreates(ctx context.Context, record []byte, in *bufio.Reader) [][]byte {
	first, ok := s.parseCreate(record)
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
	calls := []exclusiveCall{first}
	names := map[string]bool{first.name: true}
	ids := map[uint32]bool{first.xid: true}
	used := 0
	for len(calls) < 16 && len(buffered) >= 4 && len(s.seen)+len(calls) < rpcMaxCalls && s.retained+128*(len(calls)+1) <= rpcBudget-rpcLimit {
		mark := binary.BigEndian.Uint32(buffered)
		n := int(mark & 0x7fffffff)
		if mark>>31 == 0 || n > len(buffered)-4 {
			break
		}
		next, ok := s.parseCreate(buffered[4 : 4+n])
		if !ok || ids[next.xid] || names[next.name] || !bytes.Equal(first.handle, next.handle) || !bytes.Equal(first.credential, next.credential) {
			break
		}
		if s.known(next.xid) {
			break
		}
		ids[next.xid] = true
		names[next.name] = true
		calls = append(calls, next)
		used += 4 + n
		buffered = buffered[4+n:]
	}
	if len(calls) < 2 || ctx.Err() != nil {
		return nil
	}
	handles, status, attempted := s.creates.createGroup(ctx, calls)
	if !attempted {
		return nil
	}
	s.createGroups++
	s.createCalls += uint64(len(calls))
	replies := make([][]byte, 0, len(calls))
	for i, c := range calls {
		var body writer3
		if status != 0 {
			body = fail3(8, status)
		} else {
			body.word(0)
			body.boolean(true)
			body.opaque(handles[i])
			body.boolean(false) // optional attributes
			body.boolean(false)
			body.boolean(false) // directory WCC
		}
		reply := append(rpcWords(c.xid, 1, 0, 0, 0, 0), body...)
		s.keep(c.xid, rpcRecord{sha256.Sum256(c.record), reply})
		replies = append(replies, reply)
	}
	in.Discard(used)
	return replies
}

func (b *DriveBackend) createGroup(ctx context.Context, calls []exclusiveCall) ([][]byte, uint32, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v := &b.view
	if b.local != nil || b.fence != 0 || !v.active || !b.client.CheckHold(ctx, v.revision) || len(b.keys)+len(calls) > b.maxHandles || len(b.paths)+len(calls) > b.maxHandles {
		return nil, 0, false
	}
	id := b.handles[string(calls[0].handle)]
	if id == 0 || len(b.aliases[id]) != 1 {
		return nil, 0, false
	}
	var dir string
	for p := range b.aliases[id] {
		dir = p
	}
	parent, ok := v.fetch(dir, id)
	if !ok || parent.Mode&0300 != 0300 {
		return nil, 0, false
	}
	if left, known := b.roomLeft(ctx); known && left <= 0 {
		return nil, 0, false // each is refused on its own
	}
	ops := make([]drive.Operation, 0, len(calls))
	for _, c := range calls {
		if _, found, known := v.child(parent, c.name); found || !known {
			return nil, 0, false
		}
		ops = append(ops, drive.Operation{Kind: "create", Path: path.Join(dir, c.name), Mode: 0600, CreateVerifier: c.data})
	}
	rev := v.revision
	names := v.snapshotNames()
	v.reset()
	b.lastEntry, b.lastRevision = drive.Entry{}, 0
	posts, err := b.client.ExclusivePosts(ctx, rev, ops)
	if err != nil {
		code := backendStatus(err)
		b.room.result(code, 8, 0)
		return nil, code, true
	}
	b.room.spend(len(calls), 0)
	handles := make([][]byte, len(posts))
	for i, e := range posts {
		h, err := b.remember(e)
		if err != nil {
			return nil, 5, true
		}
		handles[i] = h
	}
	if v.begin(v.epoch+1, rev+1) {
		v.restoreNames(names)
		for _, e := range posts {
			v.save(e)
			v.names.include(e.Path)
		}
	}
	for _, e := range posts {
		b.initial[e.Inode] = e.Version
	}
	return handles, 0, true
}
