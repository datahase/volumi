package nfs3

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"

	"volumi.local/server/drive"
)

type procedureStub struct {
	calls  int
	q      Request
	out    Result
	status uint32
}

func (p *procedureStub) Do(_ context.Context, q Request) (Result, uint32) {
	p.calls++
	p.q = q
	return p.out, p.status
}
func words3(v ...uint32) []byte {
	var b bytes.Buffer
	if err := binary.Write(&b, binary.BigEndian, v); err != nil {
		panic(err)
	}
	return b.Bytes()
}
func exact3(t *testing.T, got, want []byte) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Fatalf("got %x, want %x", got, want)
	}
}
func TestWireReadAndAttributes(t *testing.T) {
	p := &procedureStub{out: Result{Entry: drive.Entry{Kind: "file", Mode: 0640, Links: 2, Size: 3, Inode: 1<<32 | 77, ModifiedNs: 2000000004}, Data: []byte("abc"), EOF: true}}
	s := Service{Backend: p, UID: 501, GID: 20}
	ctx := context.Background()
	attrs := words3(1, 0640, 2, 501, 20, 0, 3, 0, 3, 0, 0, 0, 1, 1, 77, 2, 4, 2, 4, 2, 4)
	exact3(t, s.Call(ctx, 1, words3(1, 0x41000000)), append(words3(0), attrs...))
	read := s.Call(ctx, 6, words3(1, 0x41000000, 0, 0, 5))
	exact3(t, read, bytes.Join([][]byte{words3(0, 1), attrs, words3(3, 1, 3, 0x61626300)}, nil))
	if p.q.Count != 5 || string(p.q.Handle) != "A" {
		t.Fatal(p.q)
	}
	p.out.Data = nil
	exact3(t, s.Call(ctx, 6, words3(1, 0x41000000, 1, 5, 1)), bytes.Join([][]byte{words3(0, 1), attrs, words3(0, 1, 0)}, nil))
	if p.q.Offset != 1<<32|5 {
		t.Fatal(p.q)
	}
	p.status = 70
	exact3(t, s.Call(ctx, 6, words3(1, 0x41000000, 0, 1, 2)), words3(70, 0))
}
func TestWireWrite(t *testing.T) {
	p := &procedureStub{}
	s := Service{Backend: p, Verifier: [8]byte{1, 2, 3, 4, 5, 6, 7, 8}}
	call := func(b []byte) []byte { return s.Call(context.Background(), 7, b) }
	payload := words3(1, 0x41000000, 0, 13, 3, 0, 3, 0x61006200)
	for i := 0; i < len(payload); i++ {
		exact3(t, call(payload[:i]), words3(22, 0, 0))
	}
	for _, bad := range [][]byte{append(bytes.Clone(payload), 0), words3(1, 0x41000000, 0, 13, 2, 0, 3, 0x61006200), words3(1, 0x41000000, 0, 13, 3, 0, 3, 0x61006201)} {
		exact3(t, call(bad), words3(22, 0, 0))
	}
	for _, stable := range []uint32{1, 2} {
		exact3(t, call(words3(1, 0x41000000, 0, 13, 3, stable, 3, 0x61006200)), words3(10004, 0, 0))
	}
	exact3(t, s.Call(context.Background(), 21, words3(1, 0x41000000, 0, 13, 3)), words3(10004, 0, 0))
	if p.calls != 0 {
		t.Fatal("invalid write dispatched")
	}
	exact3(t, call(payload), words3(0, 0, 0, 3, 0, 0x01020304, 0x05060708))
	if p.calls != 1 || p.q.Offset != 13 || p.q.Count != 3 || string(p.q.Data) != "a\x00b" {
		t.Fatal(p.q)
	}
	p.status = 28
	exact3(t, call(payload), words3(28, 0, 0))
}
func TestWireNamespace(t *testing.T) {
	p := &procedureStub{out: Result{Handle: []byte("Z")}}
	s := Service{Backend: p}
	ctx := context.Background()
	const a, b, x, y = 0x41000000, 0x42000000, 0x78000000, 0x79000000
	exact3(t, s.Call(ctx, 3, words3(1, a, 1, x)), words3(0, 1, 0x5a000000, 0, 0))
	exact3(t, s.Call(ctx, 14, words3(1, a, 1, x, 1, b, 1, y)), words3(0, 0, 0, 0, 0))
	if string(p.q.Handle) != "A" || string(p.q.Other) != "B" || p.q.Name != "x" || p.q.NewName != "y" {
		t.Fatal(p.q)
	}
	exact3(t, s.Call(ctx, 15, words3(1, a, 1, b, 1, x)), words3(0, 0, 0, 0))
	if string(p.q.Other) != "B" || p.q.Name != "x" {
		t.Fatal(p.q)
	}
	created := words3(0, 1, 1, 0x5a000000, 0, 0, 0)
	exact3(t, s.Call(ctx, 8, words3(1, a, 1, x, 1, 1, 0644, 0, 0, 0, 0, 0)), created)
	if p.q.Mode == nil || *p.q.Mode != 0644 {
		t.Fatal(p.q)
	}
	exact3(t, s.Call(ctx, 9, words3(1, a, 1, x, 0, 0, 0, 0, 0, 0)), created)
	exact3(t, s.Call(ctx, 10, words3(1, a, 1, x, 0, 0, 0, 0, 0, 0, 1, y)), created)
	if p.q.Target != "y" {
		t.Fatal(p.q)
	}
	exact3(t, s.Call(ctx, 2, words3(1, a, 0, 0, 0, 1, 0, 0, 0, 0, 0)), words3(0, 0, 0))
	if p.q.Size == nil || *p.q.Size != 0 {
		t.Fatal("lost explicit truncate")
	}
	original := p.calls
	exact3(t, s.Call(ctx, 2, words3(1, a, 0, 1, 501, 0, 0, 0, 0, 0)), words3(10004, 0, 0))
	exact3(t, s.Call(ctx, 8, words3(1, a, 1, x, 0, 0, 0, 0, 0, 0, 0)), words3(10004, 0, 0))
	exact3(t, s.Call(ctx, 12, words3(1, a, 2, 0x2e2e0000)), words3(22, 0, 0))
	exact3(t, s.Call(ctx, 14, words3(1, a, 1, x, 1, b, 1, y, 0)), words3(22, 0, 0, 0, 0))
	if p.calls != original {
		t.Fatal("unsupported mutation reached backend")
	}
}
func TestWireDirectoryCookies(t *testing.T) {
	p := &procedureStub{out: Result{Entries: []drive.Entry{{Path: "/a", Inode: 5}, {Path: "/b", Inode: 6}}}}
	s := Service{Backend: p}
	list := func(cookie uint32, v []byte, count uint32) []byte {
		return s.Call(context.Background(), 16, bytes.Join([][]byte{words3(1, 0x41000000, 0, cookie), v, words3(count)}, nil))
	}
	exact3(t, list(0, make([]byte, 8), 51), words3(10005, 0))
	first := list(0, make([]byte, 8), 52)
	if len(first) != 52 {
		t.Fatalf("%x", first)
	}
	v := first[8:16]
	exact3(t, first[16:], words3(1, 0, 5, 1, 0x61000000, 0, 1, 0, 0))
	second := list(1, v, 52)
	exact3(t, second[16:], words3(1, 0, 6, 1, 0x62000000, 0, 2, 0, 1))
	p.out.Entries[1].Path = "/c"
	exact3(t, list(1, v, 52), words3(10003, 0))
}
