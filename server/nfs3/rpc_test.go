package nfs3

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var rpcExport = "/" + strings.Repeat("a", 64)

func rpcString(s string) []byte {
	b := append(rpcWords(uint32(len(s))), s...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}
func rpcCall(xid, program, proc, uid uint32, args []byte) []byte {
	return append(rpcWords(xid, 0, 2, program, 3, proc, 1, 24, 1, 1, 0x68000000, uid, 20, 0, 0, 0), args...)
}
func rpcPipe(t *testing.T, s *RPC) net.Conn {
	t.Helper()
	c, server := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), server) }()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	t.Cleanup(func() {
		c.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(2 * time.Second):
			t.Error("Serve did not return")
		}
	})
	return c
}
func rpcExchange(c net.Conn, request, expect []byte) error {
	body := append(rpcWords(3), request[:3]...)
	body = append(body, rpcWords(1<<31|uint32(len(request)-3))...)
	body = append(body, request[3:]...)
	if _, err := c.Write(body); err != nil {
		return err
	}
	want := append(rpcWords(1<<31|uint32(len(expect))), expect...)
	got := make([]byte, len(want))
	if _, err := io.ReadFull(c, got); err != nil {
		return err
	}
	if !bytes.Equal(got, want) {
		return errors.New("RPC reply mismatch")
	}
	return nil
}

func TestRPCWire(t *testing.T) {
	var calls atomic.Int32
	root := []byte{1, 2, 3}
	s, err := NewRPC(rpcExport, 501, root, func(_ context.Context, p uint32, args []byte) []byte {
		calls.Add(1)
		if p != 7 || !bytes.Equal(args, rpcWords(88)) {
			t.Error("wrong procedure body")
		}
		return rpcWords(0, 77)
	})
	if err != nil {
		t.Fatal(err)
	}
	root[0] = 99
	c := rpcPipe(t, s)
	tx := func(msg, reply []byte) {
		t.Helper()
		if err := rpcExchange(c, msg, reply); err != nil {
			t.Fatal(err)
		}
	}
	tx(rpcWords(1, 0, 2, 100003, 3, 0, 0, 0, 0, 0), rpcWords(1, 1, 0, 0, 0, 0))
	tx(rpcCall(2, 100003, 7, 501, rpcWords(88)), rpcWords(2, 1, 1, 1, 1))
	tx(rpcCall(3, 100005, 1, 0, rpcString(rpcExport)), rpcWords(3, 1, 1, 1, 1))
	tx(rpcCall(4, 100005, 1, 501, rpcString("/wrong")), rpcWords(4, 1, 0, 0, 0, 0, 13))
	tx(rpcCall(5, 100005, 1, 501, rpcString(rpcExport)), rpcWords(5, 1, 0, 0, 0, 0, 0, 3, 0x01020300, 1, 1))
	tx(rpcCall(6, 100003, 7, 0, rpcWords(88)), rpcWords(6, 1, 1, 1, 1))
	tx(rpcCall(7, 100003, 22, 501, nil), rpcWords(7, 1, 0, 0, 0, 3))
	req := rpcCall(8, 100003, 7, 501, rpcWords(88))
	reply := rpcWords(8, 1, 0, 0, 0, 0, 0, 77)
	second := rpcPipe(t, s)
	result := make(chan error, 1)
	go func() { result <- rpcExchange(second, req, reply) }()
	tx(req, reply)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	tx(rpcCall(8, 100003, 7, 501, rpcWords(77)), rpcWords(8, 1, 0, 0, 0, 4))
	tx(req, reply)
	tx(rpcCall(9, 100005, 3, 501, rpcString(rpcExport)), rpcWords(9, 1, 0, 0, 0, 0))
	tx(req, reply) // a repeat only gets the old answer, and runs nothing
	if calls.Load() != 1 {
		t.Fatalf("dispatched %d times", calls.Load())
	}
}
func TestRPCInvalidAndExhaustion(t *testing.T) {
	var count int
	fn := func(context.Context, uint32, []byte) []byte { count++; return []byte{1} }
	for _, name := range []string{"", rpcExport + "/", strings.ToUpper(rpcExport), rpcExport[1:]} {
		if _, err := NewRPC(name, 0, []byte{1}, fn); err == nil {
			t.Fatal("invalid export accepted")
		}
	}
	s, err := NewRPC(rpcExport, 501, []byte{1}, fn)
	if err != nil {
		t.Fatal(err)
	}
	check := func(req, want []byte) {
		t.Helper()
		if got := s.answer(context.Background(), req); !bytes.Equal(got, want) {
			t.Fatalf("got %x, want %x", got, want)
		}
	}
	check(rpcWords(1), rpcWords(1, 1, 0, 0, 0, 4))
	check(rpcWords(2, 0, 3, 100003, 3, 0), rpcWords(2, 1, 1, 0, 2, 2))
	check(rpcWords(3, 0, 2, 100003, 3, 7, 1, 401), rpcWords(3, 1, 1, 1, 1))
	check(rpcCall(4, 100005, 1, 501, rpcWords(0xffffffff)), rpcWords(4, 1, 0, 0, 0, 4))
	malformed := rpcCall(5, 100005, 1, 501, rpcString(rpcExport))
	malformed[len(malformed)-1] = 1
	check(malformed, rpcWords(5, 1, 0, 0, 0, 4))
	s.mounted = true
	req := rpcCall(6, 100003, 7, 501, nil)
	check(req, rpcWords(6, 1, 0, 0, 0, 5))
	s.retained = rpcBudget
	check(rpcCall(7, 100003, 7, 501, nil), rpcWords(7, 1, 0, 0, 0, 5))
	check(req, rpcWords(6, 1, 0, 0, 0, 5))
	check(rpcCall(8, 100005, 3, 501, rpcString(rpcExport)), rpcWords(8, 1, 0, 0, 0, 0))
	if s.mounted {
		t.Fatal("UMNT denied while full")
	}
	if count != 1 {
		t.Fatal("redispatched malformed result or admitted at capacity")
	}
}
func TestRPCFramingAndCancel(t *testing.T) {
	for _, b := range [][]byte{rpcWords(1<<31 | rpcLimit + 1), bytes.Repeat(rpcWords(0), 64), rpcWords(1<<31 | 4), nil} {
		c, server := net.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- new(RPC).Serve(ctx, server) }()
		c.SetDeadline(time.Now().Add(time.Second))
		if b == nil {
			cancel()
		} else {
			_, _ = c.Write(b)
			c.Close()
		}
		select {
		case err := <-done:
			if err == nil || b == nil && !errors.Is(err, context.Canceled) {
				t.Errorf("unexpected result %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("blocked framing")
		}
		c.Close()
		cancel()
	}
}

func TestDarwinSetupOnly(t *testing.T) {
	s, err := NewRPC(rpcExport, 501, []byte("root"), func(context.Context, uint32, []byte) []byte { return rpcWords(0) })
	if err != nil {
		t.Fatal(err)
	}
	s.EnableDarwinSetup()
	c := rpcPipe(t, s)
	for _, row := range []struct{ msg, reply []byte }{
		{rpcCall(1, 100003, 0, 0, nil), rpcWords(1, 1, 0, 0, 0, 0)},
		{rpcCall(2, 100005, 1, 0, rpcString("/wrong")), rpcWords(2, 1, 0, 0, 0, 0, 13)},
		{rpcCall(3, 100005, 1, 0, rpcString(rpcExport)), rpcWords(3, 1, 0, 0, 0, 0, 0, 4, 0x726f6f74, 1, 1)},
		{rpcCall(4, 100003, 7, 0, nil), rpcWords(4, 1, 1, 1, 1)},
		// macOS reads a program as root to check its signature.
		{rpcCall(5, 100003, 6, 0, nil), rpcWords(5, 1, 0, 0, 0, 0, 0)},
		{rpcCall(6, 100003, 3, 0, nil), rpcWords(6, 1, 0, 0, 0, 0, 0)},
		{rpcCall(7, 100003, 2, 0, nil), rpcWords(7, 1, 1, 1, 1)},
		{rpcCall(8, 100003, 12, 0, nil), rpcWords(8, 1, 1, 1, 1)},
		{rpcCall(9, 100003, 21, 0, nil), rpcWords(9, 1, 1, 1, 1)},
		{rpcCall(10, 100003, 6, 502, nil), rpcWords(10, 1, 1, 1, 1)},
	} {
		if err := rpcExchange(c, row.msg, row.reply); err != nil {
			t.Fatal(err)
		}
	}
}

// macOS mounts with version 3 of the mount protocol and unmounts with version 1.
func TestDarwinGoodbye(t *testing.T) {
	s, err := NewRPC(rpcExport, 501, []byte("root"), func(context.Context, uint32, []byte) []byte { return rpcWords(0) })
	if err != nil {
		t.Fatal(err)
	}
	s.EnableDarwinSetup()
	c := rpcPipe(t, s)
	old := func(xid, proc uint32) []byte {
		call := rpcCall(xid, 100005, proc, 501, rpcString(rpcExport))
		binary.BigEndian.PutUint32(call[16:], 1)
		return call
	}
	for _, row := range []struct{ msg, reply []byte }{
		{old(1, 1), rpcWords(1, 1, 0, 0, 0, 2, 3, 3)}, // no mount with it
		{rpcCall(2, 100005, 1, 501, rpcString(rpcExport)), rpcWords(2, 1, 0, 0, 0, 0, 0, 4, 0x726f6f74, 1, 1)},
		{old(3, 3), rpcWords(3, 1, 0, 0, 0, 0)},
	} {
		if s.Unmounted() {
			t.Fatal("too early")
		}
		if err := rpcExchange(c, row.msg, row.reply); err != nil {
			t.Fatal(err)
		}
	}
	if !s.Unmounted() {
		t.Fatal("goodbye missed")
	}
}

func TestSingleExportGrant(t *testing.T) {
	s, err := NewRPC(rpcExport, 501, []byte("root"), func(context.Context, uint32, []byte) []byte { return rpcWords(0) })
	if err != nil {
		t.Fatal(err)
	}
	s.EnableDarwinSetup()
	first, other := rpcPipe(t, s), rpcPipe(t, s)
	check := func(c net.Conn, req, reply []byte) {
		t.Helper()
		if err := rpcExchange(c, req, reply); err != nil {
			t.Fatal(err)
		}
	}
	mnt := func(xid, uid uint32) []byte { return rpcCall(xid, 100005, 1, uid, rpcString(rpcExport)) }
	deny := func(xid uint32) []byte { return rpcWords(xid, 1, 0, 0, 0, 0, 13) }
	grant := rpcWords(1, 1, 0, 0, 0, 0, 0, 4, 0x726f6f74, 1, 1)
	check(first, mnt(1, 0), grant)
	check(first, mnt(1, 0), grant)
	check(first, mnt(2, 0), deny(2))
	check(other, mnt(1, 0), deny(1))
	check(other, mnt(3, 501), deny(3))
	// Kernel metadata calls and data connections are separate from MOUNT.
	check(other, rpcCall(4, 100003, 1, 0, rpcString("root")), rpcWords(4, 1, 0, 0, 0, 0, 0))
	check(other, rpcCall(5, 100005, 3, 0, rpcString(rpcExport)), rpcWords(5, 1, 0, 0, 0, 0))
	check(first, mnt(1, 0), deny(1))
	check(other, mnt(6, 0), deny(6))
	// Another account can forge the goodbye. The next call that names a file
	// comes from the kernel and proves it false.
	if !s.Unmounted() {
		t.Fatal("goodbye missed")
	}
	check(other, rpcCall(7, 100003, 1, 501, rpcString("root")), rpcWords(7, 1, 0, 0, 0, 0, 0))
	if s.Unmounted() {
		t.Fatal("still in use")
	}
	check(first, mnt(1, 0), grant)
	check(other, mnt(8, 0), deny(8))
}

func TestNamedExportLimits(t *testing.T) {
	fn := func(context.Context, uint32, []byte) []byte { return nil }
	for _, name := range []string{"Jetson", "My Drive", "Work_2-1.0", "Projet été", strings.Repeat("𐐀", 60)} {
		if _, err := NewRPC(rpcExport+"/"+name, 501, []byte("root"), fn); err != nil {
			t.Fatal("valid name", err)
		}
	}
	for _, name := range []string{"", " ", " Space", "Space ", ".", "..", ".hidden", "A/B", "/Root", "Demo:2", "A%2fB", "Drive\x00", "Drive\n", "x\\y", "x\u202ey", "\xff", strings.Repeat("a", 61)} {
		if _, err := NewRPC(rpcExport+"/"+name, 501, []byte("root"), fn); err == nil {
			t.Fatalf("accepted invalid name %q", name)
		}
	}
	for _, path := range []string{rpcExport + "Jetson", rpcExport[:64] + "/Jetson", strings.ToUpper(rpcExport) + "/Jetson", rpcExport + "0/Jetson"} {
		if _, err := NewRPC(path, 501, []byte("root"), fn); err == nil {
			t.Fatal("invalid capability accepted")
		}
	}
}

func TestNamedExportGrant(t *testing.T) {
	name := rpcExport + "/Jetson"
	s, err := NewRPC(name, 501, []byte("root"), func(context.Context, uint32, []byte) []byte { return rpcWords(0) })
	if err != nil {
		t.Fatal(err)
	}
	s.EnableDarwinSetup()
	first, other := rpcPipe(t, s), rpcPipe(t, s)
	exchange := func(c net.Conn, id, proc uint32, path string, want []byte) {
		t.Helper()
		if err := rpcExchange(c, rpcCall(id, rpcMount, proc, 0, rpcString(path)), want); err != nil {
			t.Fatal(id, err)
		}
	}
	for i, bad := range []string{rpcExport, rpcExport + "/jetson", rpcExport + "/Jetson/", rpcExport + "/Other", rpcExport + "/Jetson/..", rpcExport[:64] + "b/Jetson", "/Jetson"} {
		id := uint32(10 + i)
		exchange(first, id, 1, bad, rpcWords(id, 1, 0, 0, 0, 0, 13))
	}
	exchange(first, 20, 1, strings.Repeat("q", 1025), rpcWords(20, 1, 0, 0, 0, 4))
	grant := rpcWords(1, 1, 0, 0, 0, 0, 0, 4, 0x726f6f74, 1, 1)
	exchange(first, 1, 1, name, grant)
	exchange(first, 1, 1, name, grant)
	exchange(other, 1, 1, name, rpcWords(1, 1, 0, 0, 0, 0, 13))
	exchange(other, 2, 3, rpcExport, rpcWords(2, 1, 1, 1, 1))
	exchange(first, 1, 1, name, grant)
	exchange(first, 3, 3, name, rpcWords(3, 1, 0, 0, 0, 0))
	exchange(first, 1, 1, name, rpcWords(1, 1, 0, 0, 0, 0, 13))
}
