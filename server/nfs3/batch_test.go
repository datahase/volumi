package nfs3

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"testing"

	"volumi.local/server/drive"
)

func batchCall(xid uint32, offset uint64, data string) []byte {
	var w writer3
	w.opaque(bytes.Repeat([]byte{1}, 32))
	w.hyper(offset)
	w.word(uint32(len(data)))
	w.word(0)
	w.opaque([]byte(data))
	return rpcCall(xid, rpcNFS, 7, 501, w)
}
func framed(msg []byte) []byte { return append(rpcWords(1<<31|uint32(len(msg))), msg...) }

func TestBatchServeAndReplay(t *testing.T) {
	for _, status := range []uint32{0, 28, 5} {
		p := &procedureStub{status: status, out: Result{Entry: drive.Entry{Inode: 3, Kind: "file", Size: 12}}}
		service := Service{Backend: p, Stable: true, Verifier: [8]byte{1}}
		s, err := NewRPC(rpcExport, 501, []byte{1}, service.Call)
		if err != nil {
			t.Fatal(err)
		}
		s.mounted = true
		s.EnableWriteBatching()
		c := rpcPipe(t, s)
		a, b := batchCall(11, 3, "abc"), batchCall(12, 6, "123456")
		if _, err := c.Write(append(framed(a), framed(b)...)); err != nil {
			t.Fatal(err)
		}
		var replay [][]byte
		for i, req := range [][]byte{a, b} {
			reply, err := rpcRead(c)
			if err != nil {
				t.Fatal(err)
			}
			want := append(rpcWords(uint32(11+i), 1, 0, 0, 0, 0), service.Call(context.Background(), 7, req[64:])...)
			if !bytes.Equal(want, reply) {
				t.Fatalf("got %x want %x", reply, want)
			}
			replay = append(replay, reply)
		}
		for i, req := range [][]byte{a, b} {
			if err := rpcExchange(c, req, replay[i]); err != nil {
				t.Fatal(err)
			}
		}
		if err := rpcExchange(c, batchCall(12, 6, "123457"), rpcWords(12, 1, 0, 0, 0, 4)); err != nil {
			t.Fatal(err)
		}
		if batches, records := s.WriteBatchStats(); batches != 1 || records != 2 || p.calls != 3 {
			t.Fatal(batches, records, p.calls)
		}
	}
}
func TestBatchBoundaries(t *testing.T) {
	p := &procedureStub{}
	svc := Service{Backend: p, Stable: true, Verifier: [8]byte{1}}
	s, err := NewRPC(rpcExport, 501, []byte{1}, svc.Call)
	if err != nil {
		t.Fatal(err)
	}
	s.mounted = true
	a, b := batchCall(1, 1, "abc"), batchCall(2, 4, "de")
	attempt := func(first, buf []byte) ([][]byte, int) {
		in := bufio.NewReaderSize(bytes.NewReader(buf), len(buf))
		if _, err := in.Peek(len(buf)); err != nil {
			t.Fatal(err)
		}
		replies := s.tryBatch(context.Background(), first, in)
		return replies, in.Buffered()
	}
	check := func(first, buf []byte) {
		t.Helper()
		if replies, left := attempt(first, buf); len(replies) != 0 || left != len(buf) {
			t.Fatal("consumed nonbatch", left)
		}
	}
	for i := 0; i < len(framed(b)); i++ {
		check(a, framed(b)[:i])
	}
	check(batchCall(1, 0, "abcd"), framed(b))
	check(a, framed(batchCall(1, 4, "de")))
	check(a, framed(batchCall(2, 5, "de")))
	check(a, framed(batchCall(2, 4, "")))
	check(a, append(rpcWords(uint32(len(b))), b...))
	for _, offset := range []int{8, 12, 16, 20, 24, 44, 56, 60, 68, 108, 112, 116} {
		bad := bytes.Clone(b)
		binary.BigEndian.PutUint32(bad[offset:], 99)
		if offset == 108 || offset == 116 {
			binary.BigEndian.PutUint32(bad[offset:], 4)
		}
		check(a, framed(bad))
	}
	check(a, framed(append(bytes.Clone(b), 0, 0, 0, 0)))
	check(a, framed(batchCall(2, 4, string(make([]byte, maxTransfer-2)))))
	s.retained = rpcBudget - rpcLimit
	check(a, framed(b))
	s.retained = 0
	s.seen[2] = rpcRecord{}
	check(a, framed(b))
	delete(s.seen, 2)
	if p.calls != 0 {
		t.Fatal("dispatched nonbatch")
	}
	extra := framed(batchCall(3, 7, "gap"))
	replies, left := attempt(a, append(framed(b), extra...))
	if len(replies) != 2 || left != len(extra) || p.calls != 1 || string(p.q.Data) != "abcde" || p.q.Offset != 1 || p.q.Count != 5 || p.q.Stability != 0 {
		t.Fatal(left, p.q)
	}
	check(a, framed(b))
	if !bytes.Equal(s.answer(context.Background(), b), replies[1]) || p.calls != 1 {
		t.Fatal("duplicate executed")
	}
}
