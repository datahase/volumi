package nfs3

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"os"
)

// WriteLog keeps the bytes that this mount's helper accepted as UNSTABLE, for
// the helper that follows a crash. RFC 1813 lets a server lose them, because
// the client resends when the write verifier changes. The macOS client does
// not (seen on 27.2): it only commits again, and fsync succeeds over zeros. So
// nothing may be lost and the verifier stays the same.
//
// Like ReplyLog it needs no sync. A write is here before its reply. Once its
// file is in the journal a mark says at which generation, and counts only if
// the journal still has that generation after a crash.
type WriteLog struct {
	file *os.File
	end  int64
	tip  uint64 // newest generation in the journal when this helper started
	sent uint64 // newest generation that replaces bytes in here
}

const (
	writeMagic  = "volumi writes 1\n"
	writeHead   = 28 // inode, offset or generation, mtime, length. A mark has none
	maxWriteLog = 4 * maxBuffered
	noMark      = ^uint64(0) // a generation that is never reached
)

// CreateWriteLog replaces the log of an earlier mount, which has ended.
func CreateWriteLog(name string, key [32]byte, tip uint64) (*WriteLog, error) {
	f, end, err := createLog(name, writeMagic, key)
	if err != nil {
		return nil, err
	}
	return &WriteLog{file: f, end: end, tip: tip}, nil
}

// OpenWriteLog opens the log of a mount that is still attached, see OpenReplyLog.
func OpenWriteLog(name string, key [32]byte, tip uint64) (*WriteLog, error) {
	f, end, err := openLog(name, writeMagic, key, false)
	if err != nil {
		return nil, err
	}
	return &WriteLog{file: f, end: end, tip: tip}, nil
}

func (l *WriteLog) Close() error { return l.file.Close() }

func writeRecord(id, at uint64, mtime int64, data []byte) []byte {
	raw := make([]byte, 0, writeHead+len(data)+sha256.Size)
	raw = binary.BigEndian.AppendUint64(raw, id)
	raw = binary.BigEndian.AppendUint64(raw, at)
	raw = binary.BigEndian.AppendUint64(raw, uint64(mtime))
	raw = binary.BigEndian.AppendUint32(raw, uint32(len(data)))
	raw = append(raw, data...)
	sum := sha256.Sum256(raw)
	return append(raw, sum[:]...)
}

func (l *WriteLog) append(raw []byte) error {
	if _, err := l.file.WriteAt(raw, l.end); err != nil {
		return errors.Join(err, l.file.Truncate(l.end))
	}
	l.end += int64(len(raw))
	return nil
}

func (l *WriteLog) write(id uint64, off int, mtime int64, data []byte) error {
	return l.append(writeRecord(id, uint64(off), mtime, data))
}

// mark says that the journal has everything written to this file so far.
func (l *WriteLog) mark(id, generation uint64) error {
	if l == nil || l.empty() {
		return nil
	}
	l.sent = generation
	return l.append(writeRecord(id, generation, 0, nil))
}

// clear empties a log that nobody needs any more.
func (l *WriteLog) clear() error {
	if err := l.file.Truncate(int64(len(writeMagic) + sha256.Size)); err != nil {
		return err
	}
	l.end = int64(len(writeMagic) + sha256.Size)
	return nil
}
func (l *WriteLog) empty() bool { return l.end == int64(len(writeMagic)+sha256.Size) }

// Leftover is how many accepted bytes only the write log has.
func (b *WorksetBackend) Leftover() (n int) {
	for _, u := range b.unstable {
		n += u.size()
	}
	return n
}

// EnableWriteLog must be called before Attach. It takes back what an earlier
// helper of this mount accepted.
func (b *WorksetBackend) EnableWriteLog(l *WriteLog) error {
	in := bufio.NewReaderSize(io.NewSectionReader(l.file, l.end, 1<<62), 1<<20)
	for {
		var head [writeHead]byte
		_, err := io.ReadFull(in, head[:])
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break // never answered
		}
		n := binary.BigEndian.Uint32(head[24:])
		if err != nil || n > rpcLimit {
			return errors.Join(ErrReplyLog, err)
		}
		body := make([]byte, n+sha256.Size)
		if _, err = io.ReadFull(in, body); err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		} else if err != nil {
			return errors.Join(ErrReplyLog, err)
		}
		h := sha256.New()
		h.Write(head[:])
		h.Write(body[:n])
		if !bytes.Equal(h.Sum(nil), body[n:]) {
			return ErrReplyLog
		}
		id, at := binary.BigEndian.Uint64(head[:]), binary.BigEndian.Uint64(head[8:])
		switch u := b.unstable[id]; {
		case n > 0:
			if u == nil {
				u = &unstableFile{}
				b.unstable[id] = u
			}
			u.add(int(at), body[:n])
			u.mtime = int64(binary.BigEndian.Uint64(head[16:]))
		case at <= l.tip:
			delete(b.unstable, id)
		case at != noMark:
			// The crash took those changes, and the generation is used again.
			if _, err := l.file.WriteAt(writeRecord(id, noMark, 0, nil), l.end); err != nil {
				return err
			}
		}
		l.end += int64(writeHead + len(body))
	}
	if err := l.file.Truncate(l.end); err != nil {
		return err
	}
	l.sent = l.tip
	b.writes = l
	return nil
}
