package nfs3

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"os"
	"testing"
)

func countingRPC(t testing.TB) (*RPC, *uint32) {
	t.Helper()
	calls := new(uint32)
	s, err := NewRPC(rpcExport, 501, []byte{1}, func(context.Context, uint32, []byte) []byte {
		*calls++
		return rpcWords(0, *calls, 0, 0, 0, 0)
	})
	if err != nil {
		t.Fatal(err)
	}
	s.mounted = true
	return s, calls
}

func removeCall(xid uint32) []byte {
	return rpcCall(xid, rpcNFS, 12, 501, rpcString(fmt.Sprint("name", xid)))
}

// One mount session makes several times the old 65,536 calls. Any of them can
// be repeated at any time and is never run twice. The numbering wraps midway.
func TestRepliesOutliveTheOldLimit(t *testing.T) {
	ctx := context.Background()
	s, calls := countingRPC(t)
	total := uint32(200000)
	base := ^uint32(0) - total/2
	for i := range total {
		if reply := s.answer(ctx, removeCall(base+i)); binary.BigEndian.Uint32(reply[28:]) != i+1 {
			t.Fatal(i, reply)
		}
		if i%997 == 0 { // the oldest, a middle and the newest call
			for _, old := range []uint32{0, i / 2, i} {
				if reply := s.answer(ctx, removeCall(base+old)); binary.BigEndian.Uint32(reply[28:]) != old+1 {
					t.Fatal("ran again", i, old)
				}
			}
		}
	}
	if *calls != total || len(s.seen) >= 2*segmentCalls || s.retained > 1<<20 {
		t.Fatal(*calls, len(s.seen), s.retained)
	}
	// A different call under a used number is refused, not run.
	if reply := s.answer(ctx, rpcCall(base+5, rpcNFS, 12, 501, rpcString("other"))); !bytes.Equal(reply, rpcWords(base+5, 1, 0, 0, 0, 4)) || *calls != total {
		t.Fatal(reply)
	}
	if !s.known(base) || !s.known(base+total-1) || s.known(base+total) {
		t.Fatal("batch probe")
	}
	t.Logf("calls=%d memory=%d replies, %d segments, disk=%d bytes", total, len(s.seen), len(s.segments), s.spilled)
}

// A call whose history cannot be read is neither run nor reported as new.
func TestRepliesDamaged(t *testing.T) {
	ctx := context.Background()
	s, calls := countingRPC(t)
	for i := range uint32(3 * segmentCalls) {
		s.answer(ctx, removeCall(1+i))
	}
	before := *calls
	if _, err := s.spill.WriteAt([]byte{0xff}, s.segments[0].at+60); err != nil {
		t.Fatal(err)
	}
	if reply := s.answer(ctx, removeCall(9)); !bytes.Equal(reply, rpcWords(9, 1, 0, 0, 0, 5)) || *calls != before || !s.known(9) {
		t.Fatal(reply)
	}
	if reply := s.answer(ctx, removeCall(before+1)); binary.BigEndian.Uint32(reply[28:]) != before+1 {
		t.Fatal("later calls must go on", reply)
	}
}

// Without disk space the replies stay in memory up to the old bound. Then new
// calls are refused before they run, old ones are still answered, and the
// session continues once space returns.
func TestRepliesBackpressure(t *testing.T) {
	ctx := context.Background()
	s, calls := countingRPC(t)
	closed, err := os.CreateTemp(t.TempDir(), "x")
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	s.spill = closed
	i := uint32(1)
	for ; i <= rpcMaxCalls; i++ {
		s.answer(ctx, removeCall(i))
	}
	if reply := s.answer(ctx, removeCall(i)); !bytes.Equal(reply, rpcWords(i, 1, 0, 0, 0, 5)) || *calls != rpcMaxCalls {
		t.Fatal(reply, *calls)
	}
	if reply := s.answer(ctx, removeCall(1)); binary.BigEndian.Uint32(reply[28:]) != 1 {
		t.Fatal("lost a reply")
	}
	s.spill = nil
	if reply := s.answer(ctx, removeCall(i)); binary.BigEndian.Uint32(reply[28:]) != i {
		t.Fatal("did not recover", reply)
	}
	if len(s.seen) >= 2*segmentCalls || !s.known(1) {
		t.Fatal(len(s.seen))
	}
}

func BenchmarkRepliesRandomNumbers(b *testing.B) {
	ctx := context.Background()
	s, _ := countingRPC(b)
	var xid [4]byte
	for range b.N {
		rand.Read(xid[:])
		s.answer(ctx, removeCall(binary.BigEndian.Uint32(xid[:])))
	}
}
