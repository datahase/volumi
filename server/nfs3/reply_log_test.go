package nfs3

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func loggedRPC(t testing.TB, l *ReplyLog) (*RPC, *uint32) {
	t.Helper()
	s, calls := countingRPC(t)
	s.set = NewDetachedBackend([32]byte{1})
	if err := s.EnableReplyLog(l); err != nil {
		t.Fatal(err)
	}
	return s, calls
}

// Far more replies than fit in memory come back, across a numbering wrap. Only
// those newer than the journal, and a record cut by the crash, are forgotten.
func TestReplyLogReload(t *testing.T) {
	ctx := context.Background()
	name := filepath.Join(t.TempDir(), "log")
	key := [32]byte{7}
	l, err := CreateReplyLog(name, key, 5)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := loggedRPC(t, l)
	const total = 5*segmentCalls + 77
	base := ^uint32(0) - 3000
	for i := range uint32(total) {
		if i == total-10 {
			l.tip = 6 // stands for a change that the journal may lose
		}
		s.answer(ctx, removeCall(base+i))
	}
	whole := l.end
	if len(s.seen) >= 2*segmentCalls || s.spill != nil {
		t.Fatal(len(s.seen))
	}
	l.file.WriteAt([]byte("torn"), l.end)
	l.Close()

	for round, readOnly := range []bool{true, false, false} {
		if l, err = OpenReplyLog(name, key, 5, readOnly); err != nil {
			t.Fatal(err)
		}
		s, calls := loggedRPC(t, l)
		for i := range uint32(total - 10) {
			if i%7 != 0 && i < total-1100 {
				continue
			}
			if reply := s.answer(ctx, removeCall(base+i)); binary.BigEndian.Uint32(reply[28:]) != i+1 || *calls != 0 {
				t.Fatal(readOnly, i, reply)
			}
		}
		// The second round runs the lost change again, and the third finds that.
		if s.answer(ctx, removeCall(base+total-10)); *calls != uint32(1-round/2) {
			t.Fatal("a lost change", round, *calls)
		}
		// More calls than fit in memory, on top of the loaded ones.
		for i := range uint32(3 * segmentCalls) {
			s.answer(ctx, removeCall(base+total+i))
		}
		for _, i := range []uint32{0, total - 11, total - 10, total, total + 3*segmentCalls - 1} {
			before := *calls
			if s.answer(ctx, removeCall(base+i)); *calls != before {
				t.Fatal("ran again", readOnly, i)
			}
		}
		l.Close()
		if info, _ := os.Stat(name); readOnly && info.Size() != whole+4 {
			t.Fatal("a read-only log changed")
		} else if !readOnly {
			os.Truncate(name, whole) // cut inside a later record, as a kill can
		}
	}

	if _, err := OpenReplyLog(name, [32]byte{8}, 5, false); !errors.Is(err, ErrReplyLog) {
		t.Fatal("log of another mount", err)
	}
	raw, _ := os.ReadFile(name)
	os.WriteFile(name, append(bytes.Clone(raw[:300]), append([]byte{raw[300] ^ 1}, raw[301:]...)...), 0600)
	if l, err = OpenReplyLog(name, key, 5, false); err != nil {
		t.Fatal(err)
	}
	s, _ = countingRPC(t)
	s.set = NewDetachedBackend([32]byte{1})
	if err := s.EnableReplyLog(l); !errors.Is(err, ErrReplyLog) {
		t.Fatal("damage", err)
	}
}

// A reply that cannot be written stops every later sync.
func TestReplyLogUnwritable(t *testing.T) {
	l, err := CreateReplyLog(filepath.Join(t.TempDir(), "log"), [32]byte{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := loggedRPC(t, l)
	if open, err := l.gate(); err != nil {
		t.Fatal(err)
	} else {
		open()
	}
	l.file.Close()
	s.answer(context.Background(), removeCall(1))
	if _, err := l.gate(); err == nil {
		t.Fatal("a change could become durable without its reply")
	}
}
