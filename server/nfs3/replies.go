package nfs3

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"syscall"
)

// A reply stays available for as long as this helper serves the mount. NFSv3
// has no message that says a reply arrived, and the client may repeat any
// outstanding call after a reconnect. Darwin exempts some calls from the soft
// timeout, so no age proves that a call is settled. Older replies move to an
// unlinked file. It needs no sync, because a mount never outlives the helper
// that issued its handles. In supervised mode it does, see ReplyLog, and then
// that log is the file.
const (
	segmentCalls = 1024
	replyReserve = 1 << 30 // disk space left alone. Then memory fills up, then calls are refused
	replyHead    = 48
)

type replySegment struct {
	file      *os.File
	first     uint32
	low, high int32 // range relative to first, so that it survives a wrap
	at        int64
	size      int
}

var errReplies = errors.New("NFS replay storage failed")

func appendReply(raw []byte, xid uint32, r rpcRecord, generation uint64) []byte {
	start := len(raw)
	raw = binary.BigEndian.AppendUint32(raw, xid)
	raw = append(raw, r.digest[:]...)
	raw = binary.BigEndian.AppendUint64(raw, generation)
	raw = binary.BigEndian.AppendUint32(raw, uint32(len(r.reply)))
	raw = append(raw, r.reply...)
	sum := sha256.Sum256(raw[start:])
	return append(raw, sum[:]...)
}

// nextReply returns io.EOF at the end and io.ErrUnexpectedEOF in a record
// that was not written completely.
func nextReply(in io.Reader) (xid uint32, r rpcRecord, generation uint64, err error) {
	var head [replyHead]byte
	if _, err = io.ReadFull(in, head[:]); err != nil {
		return
	}
	n := binary.BigEndian.Uint32(head[44:])
	if n > rpcLimit {
		return 0, r, 0, errReplies
	}
	body := make([]byte, n+sha256.Size)
	if _, err = io.ReadFull(in, body); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return
	}
	r.reply = body[:n:n]
	h := sha256.New()
	h.Write(head[:])
	h.Write(r.reply)
	if !bytes.Equal(h.Sum(nil), body[n:]) {
		return 0, r, 0, errReplies
	}
	copy(r.digest[:], head[4:])
	return binary.BigEndian.Uint32(head[:]), r, binary.BigEndian.Uint64(head[36:]), nil
}

// recall finds the reply to an earlier call. An error means "unknown", so the
// caller must neither run the call nor report it as new.
func (s *RPC) recall(xid uint32) (rpcRecord, bool, error) {
	if r, ok := s.seen[xid]; ok {
		return r, true, nil
	}
	// Darwin numbers calls in sequence, so a new call rarely falls in a range.
	for i := len(s.segments) - 1; i >= 0; i-- {
		g := s.segments[i]
		if d := int32(xid - g.first); d < g.low || d > g.high {
			continue
		}
		raw := make([]byte, g.size)
		if _, err := g.file.ReadAt(raw, g.at); err != nil {
			return rpcRecord{}, false, errors.Join(errReplies, err)
		}
		for in := bytes.NewReader(raw); in.Len() > 0; {
			found, r, _, err := nextReply(in)
			if err != nil {
				return rpcRecord{}, false, errReplies
			}
			if found == xid {
				return r, true, nil
			}
		}
	}
	return rpcRecord{}, false, nil
}

// known also holds back a call whose history cannot be read.
func (s *RPC) known(xid uint32) bool {
	_, ok, err := s.recall(xid)
	return ok || err != nil
}

func (s *RPC) keep(xid uint32, r rpcRecord) {
	if s.log != nil && !s.log.only {
		s.log.append(xid, r, s.generation())
	}
	s.seen[xid] = r
	s.retained += len(r.reply)
	s.order = append(s.order, xid)
	if len(s.order)%segmentCalls == 0 {
		s.drain()
	}
}

// On failure every reply stays in memory, until room refuses new calls.
func (s *RPC) drain() {
	for len(s.order) >= 2*segmentCalls && s.spillOldest() == nil {
	}
}

// room reports whether another reply may be retained.
func (s *RPC) room() bool {
	fits := func() bool { return len(s.seen) < rpcMaxCalls && s.retained <= rpcBudget-rpcLimit }
	if !fits() {
		s.drain()
	}
	return fits()
}

func (s *RPC) spillOldest() error {
	if s.log != nil && !s.log.only {
		if s.log.err == nil {
			s.indexOldest(s.log.file, s.oldest)
		}
		return s.log.err
	}
	if s.spill == nil {
		f, err := os.CreateTemp("", "volumi-replies-*")
		if err != nil {
			return err
		}
		if err := os.Remove(f.Name()); err != nil {
			return errors.Join(err, f.Close())
		}
		s.spill = f
	}
	var raw []byte
	for _, xid := range s.order[:segmentCalls] {
		raw = appendReply(raw, xid, s.seen[xid], 0)
	}
	var disk syscall.Statfs_t
	if err := syscall.Fstatfs(int(s.spill.Fd()), &disk); err != nil {
		return err
	}
	if uint64(disk.Bavail)*uint64(disk.Bsize) < replyReserve+uint64(len(raw)) {
		return syscall.ENOSPC
	}
	if _, err := s.spill.WriteAt(raw, s.spilled); err != nil {
		return err
	}
	s.indexOldest(s.spill, s.spilled)
	s.spilled += int64(len(raw))
	return nil
}

// indexOldest forgets the oldest replies in memory. The file holds them at at.
func (s *RPC) indexOldest(file *os.File, at int64) {
	batch := s.order[:segmentCalls]
	g := replySegment{file: file, first: batch[0], at: at}
	for _, xid := range batch {
		d := int32(xid - g.first)
		g.low, g.high = min(g.low, d), max(g.high, d)
		n := len(s.seen[xid].reply)
		g.size += replyHead + n + sha256.Size
		s.retained -= n
		delete(s.seen, xid)
	}
	s.segments = append(s.segments, g)
	s.order = append([]uint32(nil), s.order[segmentCalls:]...)
	s.oldest = at + int64(g.size)
}
