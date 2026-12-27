package nfs3

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"volumi.local/server/bridge"
)

type oldCall struct {
	what          string
	record, reply []byte
}

// The default mode over TCP. The connection breaks before, during and after the
// replies, the helper loses every fourth answer of the server after a commit,
// and the client repeats everything in another order while the call numbers
// start over. Every call runs once, and an old one never runs again.
func TestReplayAcrossReconnects(t *testing.T) {
	for _, lanes := range []bool{true, false} {
		t.Run(fmt.Sprint("lanes=", lanes), func(t *testing.T) { replayAcrossReconnects(t, lanes) })
	}
}

func replayAcrossReconnects(t *testing.T, lanes bool) {
	r := newLaneRig(t, lanes)
	r.xid.Store(^uint32(0) - 120)
	rng := rand.New(rand.NewSource(7))
	attrs := rpcWords(1, 0640, 0, 0, 0, 0, 0)
	call := func(proc uint32, args []byte) []byte {
		r.xid.CompareAndSwap(0, 1) // the mount call had number 1
		return r.call(proc, args)
	}
	var posts, lost atomic.Int32
	lose := func(q *http.Request) {
		time.Sleep(time.Millisecond)
		if q.Method == "POST" && posts.Add(1)%4 == 0 {
			lost.Add(1)
			panic(http.ErrAbortHandler)
		}
	}
	var all []oldCall
	cut, answeredEarly := 0, 0
	for round := range 14 {
		name := func(kind string) string { return fmt.Sprint(kind, round) }
		var f [4][]byte
		for i := range f {
			r.xid.CompareAndSwap(0, 1)
			f[i] = r.make(8, r.root, fmt.Sprint("file", round, "-", i))
		}
		ops := []oldCall{
			{"create", call(8, append(append(named(r.root, name("create")), rpcWords(1)...), attrs...)), nil},
			{"mkdir", call(9, append(named(r.root, name("dir")), attrs...)), nil},
			{"symlink", call(10, append(append(named(r.root, name("symlink")), attrs...), rpcString("target")...)), nil},
			{"rename", call(14, append(named(r.root, fmt.Sprint("file", round, "-0")), named(r.root, name("renamed"))...)), nil},
			{"remove", call(12, named(r.root, fmt.Sprint("file", round, "-1"))), nil},
			{"link", call(15, append(handleArg(f[2]), named(r.root, name("link"))...)), nil},
			{"write", call(7, writeArg(f[3], 0, []byte("old"))), nil},
		}
		start := r.revision()
		r.after.Store(&lose)
		for range 1 + rng.Intn(3) {
			c := r.dial()
			for _, i := range rng.Perm(len(ops)) {
				c.send(ops[i].record)
			}
			time.Sleep(time.Duration(rng.Intn(60)) * time.Millisecond)
			c.c.Close()
			cut++
			time.Sleep(time.Millisecond)
			for i := range ops {
				if reply := c.within(binary.BigEndian.Uint32(ops[i].record), 0); reply != nil {
					if ops[i].reply == nil {
						answeredEarly++
					} else if !bytes.Equal(reply, ops[i].reply) {
						t.Fatalf("%s: %x, first %x", ops[i].what, reply, ops[i].reply)
					}
					ops[i].reply = reply
				}
			}
		}
		r.conn = r.dial()
		for range 2 {
			for _, i := range rng.Perm(len(ops)) {
				r.conn.send(ops[i].record)
			}
		}
		for i, op := range ops {
			for range 2 {
				reply := r.conn.wait(binary.BigEndian.Uint32(op.record))
				if status(reply) != 0 || op.reply != nil && !bytes.Equal(reply, op.reply) {
					t.Fatalf("round %d, %s: %x, first %x", round, op.what, reply, op.reply)
				}
				op.reply = reply
			}
			ops[i] = op
		}
		r.after.Store(nil)
		if got := r.revision() - start; got != uint64(len(ops)) {
			t.Fatal("changes on the server", got, "for calls", len(ops))
		}
		all = append(all, ops...)
	}
	if wrapped := r.xid.Load() < 1<<20; !wrapped || lost.Load() == 0 || answeredEarly == 0 {
		t.Fatal("the test did not reach its cases", r.xid.Load(), lost.Load(), answeredEarly)
	}

	// Newer calls undo what the old ones did, and push them out of memory.
	r.do(7, 0, writeArg(r.do(3, 0, named(r.root, "file0-3"))[32:64], 0, []byte("new")))
	r.do(12, 0, named(r.root, "create0"))
	r.do(12, 0, named(r.root, "symlink0"))
	r.do(12, 0, named(r.root, "link0"))
	r.do(13, 0, named(r.root, "dir0"))
	r.make(8, r.root, "file0-0")
	r.make(8, r.root, "file0-1")
	for range 2*segmentCalls + 50 {
		r.do(9, 17, append(named(r.root, "file0-1"), attrs...)) // exists, changes nothing
	}
	if len(r.rpc.segments) == 0 {
		t.Fatal("nothing left memory")
	}
	start := r.revision()
	r.conn.c.Close()
	r.conn = r.dial()
	for _, op := range all {
		if reply := r.conn.wait(r.conn.send(op.record)); !bytes.Equal(reply, op.reply) {
			t.Fatalf("late %s: %x, first %x", op.what, reply, op.reply)
		}
	}
	if r.revision() != start || string(r.content("/file0-3")) != "new" {
		t.Fatal("an old call changed something", r.revision()-start)
	}

	// Another helper process on the same drive does not know the old handles.
	ctx := context.Background()
	c, err := bridge.New(r.api, "workspace", "synthetic")
	r.must(err)
	defer c.Close()
	r.must(c.Open(ctx, filepath.Join(r.dir, "next"), false))
	b, root, err := NewDriveBackend(ctx, c)
	r.must(err)
	b.inspect = true
	service := &Service{Backend: b, UID: 501, Stable: true, Verifier: [8]byte{2}}
	next, err := NewRPC(rpcExport, 501, root, service.Call)
	r.must(err)
	next.mounted = true
	for _, op := range all[:7] {
		if got := status(next.answer(ctx, op.record)); got != 70 && got != 10001 {
			t.Fatal("a new helper ran an old", op.what, got)
		}
	}
	if r.revision() != start {
		t.Fatal("a new helper ran an old call")
	}
	t.Logf("%d calls, %d broken connections, %d lost server answers, %d answered before a break", len(all), cut, lost.Load(), answeredEarly)
}
