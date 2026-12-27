package nfs3

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"sync"
	"syscall"
)

// ReplyLog keeps the replies of one mount for the helper that follows a
// crash. The client repeats every call that was outstanding. Running a REMOVE,
// RENAME or CREATE twice fails, or hits a file that came later.
//
// A reply is written before the journal cursor that makes its change durable,
// so a recovered change always has its reply. The reverse is found by the
// generation: a reply newer than the journal belongs to a change that never
// happened, and is cut off. No sync is needed, because a mount does not
// survive the machine, and what one process wrote the next one reads.
type ReplyLog struct {
	mu   sync.Mutex // held from a change entering the journal to its reply here
	held bool       // by the one call that runs
	file *os.File
	end  int64
	tip  uint64
	err  error
	only bool // read only
}

const replyMagic = "volumi replies 1\n"

var ErrReplyLog = errors.New("the saved state of this mount is damaged")

func logHeader(magic string, key [32]byte) []byte {
	sum := sha256.Sum256(append([]byte(magic), key[:]...))
	return append([]byte(magic), sum[:]...)
}

func createLog(name, magic string, key [32]byte) (*os.File, int64, error) {
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, 0, err
	}
	f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, 0, err
	}
	head := logHeader(magic, key)
	if _, err = f.Write(head); err != nil {
		return nil, 0, errors.Join(err, f.Close())
	}
	return f, int64(len(head)), nil
}

func openLog(name, magic string, key [32]byte, readOnly bool) (*os.File, int64, error) {
	mode := os.O_RDWR
	if readOnly {
		mode = os.O_RDONLY
	}
	f, err := os.OpenFile(name, mode|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0, errors.Join(ErrReplyLog, err)
	}
	head := logHeader(magic, key)
	got := make([]byte, len(head))
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm() != 0600) {
		err = ErrReplyLog
	}
	if err == nil {
		_, err = io.ReadFull(f, got)
	}
	if err != nil || !bytes.Equal(got, head) {
		return nil, 0, errors.Join(ErrReplyLog, err, f.Close())
	}
	return f, int64(len(head)), nil
}

// CreateReplyLog replaces the log of an earlier mount, which has ended.
func CreateReplyLog(name string, key [32]byte, tip uint64) (*ReplyLog, error) {
	f, end, err := createLog(name, replyMagic, key)
	if err != nil {
		return nil, err
	}
	return &ReplyLog{file: f, end: end, tip: tip}, nil
}

// OpenReplyLog opens the log of a mount that is still attached. tip is the
// last generation in the journal, which nobody has open. A read-only log
// serves the time in which no helper can run.
func OpenReplyLog(name string, key [32]byte, tip uint64, readOnly bool) (*ReplyLog, error) {
	f, end, err := openLog(name, replyMagic, key, readOnly)
	if err != nil {
		return nil, err
	}
	return &ReplyLog{file: f, end: end, tip: tip, only: readOnly}, nil
}

func (l *ReplyLog) Close() error { return l.file.Close() }

func (l *ReplyLog) hold() {
	if l != nil && !l.held {
		l.mu.Lock()
		l.held = true
	}
}
func (l *ReplyLog) release() {
	if l != nil && l.held {
		l.held = false
		l.mu.Unlock()
	}
}

// gate stops every later sync once a reply could not be written. Its change
// is then never acknowledged, and the next helper does not find it.
func (l *ReplyLog) gate() (func(), error) {
	l.mu.Lock()
	if l.err != nil {
		defer l.mu.Unlock()
		return nil, l.err
	}
	return l.mu.Unlock, nil
}

func (l *ReplyLog) append(xid uint32, r rpcRecord, generation uint64) {
	l.hold()
	raw := appendReply(nil, xid, r, generation)
	if l.err == nil {
		if _, l.err = l.file.WriteAt(raw, l.end); l.err == nil {
			l.end += int64(len(raw))
		}
	}
}

// EnableReplyLog must be called after EnableDeferredSync and before Serve and
// Attach. It loads what an earlier helper of this mount answered.
func (s *RPC) EnableReplyLog(l *ReplyLog) error {
	in := bufio.NewReaderSize(io.NewSectionReader(l.file, l.end, 1<<62), 1<<20)
	s.oldest = l.end
	last := uint64(0)
	for {
		xid, r, generation, err := nextReply(in)
		if err == io.EOF || err == io.ErrUnexpectedEOF || err == nil && generation > l.tip {
			break // its change never became durable
		}
		if err != nil || generation < last {
			return errors.Join(ErrReplyLog, err)
		}
		last = generation
		l.end += int64(replyHead + len(r.reply) + sha256.Size)
		s.seen[xid] = r
		s.retained += len(r.reply)
		s.order = append(s.order, xid)
		if len(s.order) >= 2*segmentCalls {
			s.indexOldest(l.file, s.oldest)
		}
	}
	if !l.only {
		// A generation is used again after a crash. Its old reply must not be.
		if err := l.file.Truncate(l.end); err != nil {
			return err
		}
		s.set.log = l
	}
	s.log = l
	return nil
}

// generation of the newest change that this reply could depend on.
func (s *RPC) generation() uint64 {
	if s.set.ready.Load() {
		return s.set.set.Staged()
	}
	return s.log.tip
}
