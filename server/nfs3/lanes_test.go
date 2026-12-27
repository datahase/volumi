package nfs3

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// laneRig is a real store and helper with a server that can hold requests back.
type laneRig struct {
	t       *testing.T
	store   *drive.Store
	client  *bridge.Client
	other   *bridge.Client // a second device
	backend *DriveBackend
	rpc     *RPC
	addr    string
	api     string // of the server
	dir     string
	root    []byte
	cancel  context.CancelFunc
	before  atomic.Pointer[func(*http.Request)] // before the store sees it
	after   atomic.Pointer[func(*http.Request)] // before the answer leaves
	conn    *laneConn
	serving sync.WaitGroup // connections
	xid     atomic.Uint32
}

func newLaneRig(t *testing.T, on bool) *laneRig {
	t.Helper()
	r := &laneRig{t: t}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	r.must(err)
	r.must(os.Chmod(dir, 0700))
	r.store, err = drive.CreateJournal(filepath.Join(dir, "store"), 64<<20)
	r.must(err)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if f := r.before.Load(); f != nil {
			(*f)(q)
		}
		rec := httptest.NewRecorder()
		r.store.ServeHTTP(rec, q)
		if f := r.after.Load(); f != nil {
			(*f)(q)
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		w.Write(rec.Body.Bytes())
	}))
	r.api, r.dir = api.URL, dir
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	open := func(name string) *bridge.Client {
		c, err := bridge.New(api.URL, "workspace", "synthetic")
		r.must(err)
		r.must(c.Open(ctx, filepath.Join(dir, name), false))
		return c
	}
	r.client, r.other = open("journal"), open("other")
	r.backend, r.root, err = NewDriveBackend(ctx, r.client)
	r.must(err)
	r.backend.inspect = true
	service := &Service{Backend: r.backend, UID: 501, Stable: true, Verifier: [8]byte{1}}
	r.rpc, err = NewRPC(rpcExport, 501, r.root, service.Call)
	r.must(err)
	r.rpc.EnableWriteBatching()
	r.rpc.EnableContiguousWrites(r.backend)
	if on {
		r.rpc.EnableLanes(r.backend)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	r.must(err)
	r.addr = listener.Addr().String()
	accepting := make(chan struct{})
	go func() {
		defer close(accepting)
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			r.serving.Add(1)
			go func() { defer r.serving.Done(); r.rpc.Serve(ctx, c) }()
		}
	}()
	t.Cleanup(func() {
		r.before.Store(nil)
		r.after.Store(nil)
		cancel()
		listener.Close()
		<-accepting
		r.serving.Wait()
		r.client.Close()
		r.other.Close()
		api.Close()
		r.store.Close()
	})
	r.conn = r.dial()
	if got := r.conn.wait(r.conn.send(rpcCall(r.xid.Add(1), rpcMount, 1, 501, rpcString(rpcExport)))); len(got) < 28 {
		t.Fatal("mount", got)
	}
	return r
}

func (r *laneRig) must(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

type laneConn struct {
	t  *testing.T
	c  net.Conn
	mu sync.Mutex
	in map[uint32]chan []byte
	at []uint32 // order of the replies
}

func (r *laneRig) dial() *laneConn {
	c, err := net.Dial("tcp4", r.addr)
	r.must(err)
	l := &laneConn{t: r.t, c: c, in: map[uint32]chan []byte{}}
	r.t.Cleanup(func() { c.Close() })
	go func() {
		for {
			reply, err := rpcRead(c)
			if err != nil {
				return
			}
			xid := binary.BigEndian.Uint32(reply)
			l.mu.Lock()
			l.at = append(l.at, xid)
			ch := l.in[xid]
			l.mu.Unlock()
			ch <- reply
		}
	}()
	return l
}

func (l *laneConn) send(record []byte) uint32 {
	xid := binary.BigEndian.Uint32(record)
	l.mu.Lock()
	if l.in[xid] == nil {
		l.in[xid] = make(chan []byte, 4)
	}
	l.mu.Unlock()
	if _, err := l.c.Write(framed(record)); err != nil {
		l.t.Error(err)
	}
	return xid
}

func (l *laneConn) within(xid uint32, d time.Duration) []byte {
	l.mu.Lock()
	ch := l.in[xid]
	l.mu.Unlock()
	select {
	case reply := <-ch:
		return reply
	case <-time.After(d):
		return nil
	}
}

func (l *laneConn) wait(xid uint32) []byte {
	l.t.Helper()
	reply := l.within(xid, 15*time.Second)
	if reply == nil {
		l.t.Fatal("no reply to", xid)
	}
	return reply
}

// status of an NFS reply, after 24 bytes of RPC header.
func status(reply []byte) uint32 {
	if len(reply) < 28 {
		return 1 << 31
	}
	return binary.BigEndian.Uint32(reply[24:])
}

func (r *laneRig) call(proc uint32, args []byte) []byte {
	return rpcCall(r.xid.Add(1), rpcNFS, proc, 501, args)
}
func (r *laneRig) do(proc uint32, want uint32, args []byte) []byte {
	r.t.Helper()
	reply := r.conn.wait(r.conn.send(r.call(proc, args)))
	if status(reply) != want {
		r.t.Fatalf("procedure %d: status %d, want %d", proc, status(reply), want)
	}
	return reply
}

func handleArg(h []byte) []byte          { var w writer3; w.opaque(h); return w }
func named(h []byte, name string) []byte { return append(handleArg(h), rpcString(name)...) }
func writeArg(h []byte, off int, data []byte) []byte {
	w := writer3(handleArg(h))
	w.hyper(uint64(off))
	w.word(uint32(len(data)))
	w.word(0)
	w.opaque(data)
	return w
}

// make creates a file or folder and returns its handle.
func (r *laneRig) make(proc uint32, dir []byte, name string) []byte {
	r.t.Helper()
	args := named(dir, name)
	if proc == 8 {
		args = append(args, rpcWords(0)...)
	}
	reply := r.do(proc, 0, append(args, rpcWords(1, 0600|(proc&1)<<6, 0, 0, 0, 0, 0)...))
	return bytes.Clone(reply[36:68])
}

func size(reply []byte) uint64 { return binary.BigEndian.Uint64(reply[28+20:]) } // GETATTR

func (r *laneRig) content(name string) []byte {
	r.t.Helper()
	ctx := context.Background()
	e, err := r.other.Stat(ctx, name)
	r.must(err)
	data, err := r.other.Read(ctx, e, 0, int(e.Size))
	r.must(err)
	return data
}

// hold blocks each POST until the returned function runs.
func (r *laneRig) hold(when func(*http.Request) bool) (entered chan struct{}, release func()) {
	entered, gate := make(chan struct{}, 256), make(chan struct{})
	f := func(q *http.Request) {
		if when(q) {
			entered <- struct{}{}
			<-gate
		}
	}
	r.before.Store(&f)
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	r.t.Cleanup(release)
	return entered, release
}
func posted(q *http.Request) bool { return q.Method == "POST" }

// An upload fills the connection. Everything else must still be answered, and
// changes to other files must not wait for the end of the upload.
func TestLanesDuringUpload(t *testing.T) {
	const block, blocks = 16 << 10, 120
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprint("lanes ", on), func(t *testing.T) {
			r := newLaneRig(t, on)
			dir := r.make(9, r.root, "folder")
			quiet, big := r.make(8, dir, "quiet"), r.make(8, r.root, "big")
			entered, release := r.hold(posted)
			want := make([]byte, block*blocks)
			rand.New(rand.NewSource(1)).Read(want)
			var writes []uint32
			for i := range blocks {
				writes = append(writes, r.conn.send(r.call(7, writeArg(big, i*block, want[i*block:][:block]))))
			}
			<-entered // nothing of the upload can finish now
			questions := map[string]uint32{
				"details":           r.conn.send(r.call(1, handleArg(quiet))),
				"access":            r.conn.send(r.call(4, append(handleArg(quiet), rpcWords(63)...))),
				"name":              r.conn.send(r.call(3, named(dir, "quiet"))),
				"missing name":      r.conn.send(r.call(3, named(dir, "nothing"))),
				"listing":           r.conn.send(r.call(16, append(handleArg(dir), rpcWords(0, 0, 0, 0, 8192)...))),
				"free space":        r.conn.send(r.call(18, handleArg(r.root))),
				"the uploaded file": r.conn.send(r.call(1, handleArg(big))),
				"another read":      r.conn.send(r.call(6, append(handleArg(quiet), rpcWords(0, 0, 100)...))),
			}
			late := 0
			for name, xid := range questions {
				limit := 3 * time.Second
				if !on {
					limit = 100 * time.Millisecond
				}
				if r.conn.within(xid, limit) == nil {
					late++
					if on {
						t.Error("waits for the upload:", name)
					}
				}
			}
			if !on && late != len(questions) {
				t.Fatal("the control no longer shows the defect", late)
			}
			if !on {
				return
			}
			// Now the server answers again, slowly. A save elsewhere takes its turn.
			slow := func(q *http.Request) {
				if posted(q) {
					time.Sleep(5 * time.Millisecond)
				}
			}
			create := r.conn.send(r.call(8, append(named(dir, "saved"), rpcWords(0, 1, 0600, 0, 0, 0, 0, 0)...)))
			small := r.conn.send(r.call(7, writeArg(quiet, 0, []byte("small"))))
			r.before.Store(&slow)
			release()
			for _, xid := range append(writes, create, small) {
				if code := status(r.conn.wait(xid)); code != 0 {
					t.Fatal("change failed", code)
				}
			}
			r.conn.mu.Lock()
			first := 0
			for i, xid := range r.conn.at {
				if xid == create || xid == small {
					first = max(first, i)
				}
			}
			behind := len(r.conn.at) - first
			r.conn.mu.Unlock()
			if behind < blocks/2 {
				t.Error("other changes waited for most of the upload, replies after them:", behind)
			}
			if !bytes.Equal(r.content("/big"), want) || string(r.content("/folder/quiet")) != "small" || size(r.do(1, 0, handleArg(big))) != uint64(len(want)) {
				t.Fatal("content")
			}
		})
	}
}

// Overlapping writes, a truncation and a read of one file keep their order while
// other files take turns.
func TestLanesKeepFileOrder(t *testing.T) {
	r := newLaneRig(t, true)
	rng := rand.New(rand.NewSource(2))
	type file struct {
		h    []byte
		want []byte
	}
	var files []*file
	for i := range 5 {
		files = append(files, &file{h: r.make(8, r.root, fmt.Sprint("f", i))})
	}
	entered, release := r.hold(posted)
	var xids []uint32
	reads := map[uint32][]byte{}
	for range 200 {
		f := files[rng.Intn(len(files))]
		switch rng.Intn(6) {
		case 0:
			n := rng.Intn(len(f.want) + 1)
			f.want = f.want[:n:n]
			xids = append(xids, r.conn.send(r.call(2, append(handleArg(f.h), rpcWords(0, 0, 0, 1, 0, uint32(n), 0, 0, 0)...))))
		case 1:
			xid := r.conn.send(r.call(6, append(handleArg(f.h), rpcWords(0, 0, 1<<16)...)))
			reads[xid] = bytes.Clone(f.want)
			xids = append(xids, xid)
		default:
			data := make([]byte, 1+rng.Intn(3000))
			rng.Read(data)
			at := rng.Intn(len(f.want) + 1)
			f.want = append([]byte(nil), f.want...)
			if grow := at + len(data) - len(f.want); grow > 0 {
				f.want = append(f.want, make([]byte, grow)...)
			}
			copy(f.want[at:], data)
			xids = append(xids, r.conn.send(r.call(7, writeArg(f.h, at, data))))
		}
	}
	<-entered
	r.before.Store(nil)
	release()
	for _, xid := range xids {
		reply := r.conn.wait(xid)
		if status(reply) != 0 {
			t.Fatal("status", status(reply))
		}
		if want, ok := reads[xid]; ok {
			n := binary.BigEndian.Uint32(reply[28+88:])
			if got := reply[28+88+12:][:n]; !bytes.Equal(got, want) {
				t.Fatal("a read passed a change to its file", len(got), len(want))
			}
		}
	}
	for i, f := range files {
		if !bytes.Equal(r.content(fmt.Sprint("/f", i)), f.want) {
			t.Error("order of changes to one file", i)
		}
	}
}

// The server answers a question, then the write it did not see is confirmed
// first. The late answer must not be used.
func TestLanesNoOldAnswer(t *testing.T) {
	r := newLaneRig(t, true)
	f := r.make(8, r.root, "f")
	r.do(7, 0, writeArg(f, 0, []byte("one")))
	for _, proc := range []uint32{1, 3, 6} {
		r.do(1, 0, handleArg(f)) // the save itself answers the first one
		var once sync.Once
		seen, gate := make(chan struct{}), make(chan struct{})
		hold := func(q *http.Request) {
			if strings.HasPrefix(q.URL.Path, "/v1/"+map[uint32]string{1: "stat", 3: "lookup", 6: "current"}[proc]) {
				first := false
				once.Do(func() { first = true })
				if first {
					close(seen)
					<-gate
				}
			}
		}
		r.after.Store(&hold)
		question := r.conn.send(r.call(proc, map[uint32][]byte{1: handleArg(f), 3: named(r.root, "f"), 6: append(handleArg(f), rpcWords(0, 0, 100)...)}[proc]))
		<-seen
		more := bytes.Repeat([]byte{byte(proc)}, int(proc)*1000)
		r.do(7, 0, writeArg(f, 3, more))
		close(gate)
		reply := r.conn.wait(question)
		if status(reply) != 0 {
			t.Fatal(proc, status(reply))
		}
		at := map[uint32]int{1: 28 + 20, 3: 28 + 36 + 4 + 20, 6: 28 + 4 + 20}[proc]
		if got := binary.BigEndian.Uint64(reply[at:]); got != uint64(3+len(more)) {
			t.Errorf("procedure %d told size %d after %d was confirmed", proc, got, 3+len(more))
		}
	}
}

// Handles stay valid while names move and other programs look at them.
func TestLanesHandlesDuringMoves(t *testing.T) {
	r := newLaneRig(t, true)
	dirs := [][]byte{r.make(9, r.root, "a"), r.make(9, r.root, "b")}
	f, victim := r.make(8, dirs[0], "f"), r.make(8, dirs[0], "other")
	r.do(7, 0, writeArg(f, 0, []byte("kept")))
	stop := make(chan struct{})
	var looking sync.WaitGroup
	for range 4 {
		c := r.dial()
		looking.Add(1)
		go func() {
			defer looking.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if code := status(c.wait(c.send(r.call(1, handleArg(f))))); code != 0 {
					t.Error("a moved file lost its handle", code)
					return
				}
				for _, d := range dirs {
					if code := status(c.wait(c.send(r.call(3, named(d, "f"))))); code != 0 && code != 2 {
						t.Error("name", code)
						return
					}
				}
			}
		}()
	}
	rename := func(from []byte, a string, to []byte, b string) {
		r.do(14, 0, append(named(from, a), named(to, b)...))
	}
	for i := range 60 {
		rename(dirs[i%2], "f", dirs[1-i%2], "f")
		if i == 30 { // atomic save: a new file takes the name
			rename(dirs[1-i%2], "f", r.root, "aside")
			fresh := r.make(8, dirs[1-i%2], "f")
			r.do(12, 0, named(dirs[1-i%2], "f"))
			if status(r.conn.wait(r.conn.send(r.call(1, handleArg(fresh))))) != 70 {
				t.Error("a removed file keeps its handle")
			}
			rename(r.root, "aside", dirs[1-i%2], "f")
		}
	}
	close(stop)
	looking.Wait()
	r.do(1, 0, handleArg(victim))
	if string(r.content("/a/f")) != "kept" {
		t.Fatal("content")
	}
}

// Another device writes between two of our changes. The first guess is refused,
// nothing is lost, and the journal stays usable.
func TestLanesOtherDevice(t *testing.T) {
	r := newLaneRig(t, true)
	ctx := context.Background()
	apply := func(op drive.Operation) {
		t.Helper()
		rev, err := r.other.Revision(ctx)
		r.must(err)
		r.must(r.other.Apply(ctx, rev, op))
	}
	f := r.make(8, r.root, "f")
	r.do(7, 0, writeArg(f, 0, []byte("mine")))
	apply(drive.Operation{Kind: "write", Path: "/f", Offset: 4, Data: []byte(" theirs")})
	r.do(7, 0, writeArg(f, 0, []byte("MINE")))
	if got := string(r.content("/f")); got != "MINE theirs" {
		t.Fatal(got)
	}
	// A name that appeared meanwhile: guarded creation must see it, an open may use it.
	apply(drive.Operation{Kind: "create", Path: "/new", Mode: 0600, Data: []byte("theirs")})
	r.do(8, 17, append(named(r.root, "new"), rpcWords(1, 1, 0600, 0, 0, 0, 0, 0)...))
	r.do(8, 0, append(named(r.root, "new"), rpcWords(0, 1, 0600, 0, 0, 0, 0, 0)...))
	if string(r.content("/new")) != "theirs" {
		t.Fatal("an open replaced another device's file")
	}
	// The file is replaced under the same name. The old handle must not write to it.
	apply(drive.Operation{Kind: "unlink", Path: "/f"})
	apply(drive.Operation{Kind: "create", Path: "/f", Mode: 0600, Data: []byte("new")})
	r.do(7, 70, writeArg(f, 0, []byte("lost?")))
	if string(r.content("/f")) != "new" {
		t.Fatal("wrote to the wrong file")
	}
	// Someone writes just before each of our attempts.
	g := r.make(8, r.root, "g")
	var busy atomic.Int32
	race := func(q *http.Request) {
		if posted(q) && q.Header.Get("X-Test") == "" && busy.Load() > 0 && busy.Add(-1) >= 0 {
			rec, body := httptest.NewRecorder(), fmt.Sprintf(`{"id":"%032x","expectedRevision":%d,"ops":[{"kind":"utimes","path":"/new","modifiedNs":5}]}`, busy.Load()+100, r.revision())
			q := httptest.NewRequest("POST", "/v1/mutations", strings.NewReader(body))
			r.store.ServeHTTP(rec, q)
		}
	}
	r.before.Store(&race)
	busy.Store(3)
	r.do(7, 0, writeArg(g, 0, []byte("through")))
	r.before.Store(nil)
	if state, err := r.client.VerifiedState(); err != nil || state != "idle" || string(r.content("/g")) != "through" {
		t.Fatal(state, err)
	}
}

func (r *laneRig) revision() uint64 {
	rec := httptest.NewRecorder()
	r.store.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/status", nil))
	var rev uint64
	if i := strings.Index(rec.Body.String(), `"revision":`); i >= 0 {
		fmt.Sscanf(rec.Body.String()[i+11:], "%d", &rev)
	}
	return rev
}

// A repeated call runs once, on the same or a new connection. What had not
// started when a connection ended is not applied behind the client's back.
func TestLanesRepeatAndDisconnect(t *testing.T) {
	r := newLaneRig(t, true)
	f, g := r.make(8, r.root, "f"), r.make(8, r.root, "g")
	start := r.revision()
	entered, release := r.hold(posted)
	first, second := r.call(7, writeArg(f, 0, []byte("f"))), r.call(7, writeArg(g, 0, []byte("g")))
	r.conn.send(first)
	<-entered
	r.conn.send(first)
	r.conn.send(second)
	time.Sleep(50 * time.Millisecond)
	r.conn.c.Close()
	next := r.dial()
	time.Sleep(50 * time.Millisecond)
	r.before.Store(nil)
	release()
	a := next.wait(next.send(first))
	if status(a) != 0 || r.revision() != start+1 {
		t.Fatal("repeated or applied after the disconnect", r.revision()-start)
	}
	next.wait(next.send(second))
	if b := next.wait(next.send(first)); !bytes.Equal(a, b) || r.revision() != start+2 {
		t.Fatal("not exactly once", r.revision()-start)
	}
}

// A mount that ends does not wait for its queue.
func TestLanesCancel(t *testing.T) {
	r := newLaneRig(t, true)
	f := r.make(8, r.root, "f")
	start := r.revision()
	entered, release := r.hold(posted)
	for i := range 50 {
		r.conn.send(r.call(7, writeArg(f, i*2, []byte("x"))))
	}
	<-entered
	r.cancel()
	release()
	ended := make(chan struct{})
	go func() { r.serving.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("still working")
	}
	if r.revision() > start+1 {
		t.Fatal("went on with the queue", r.revision()-start)
	}
}

// A folder scan costs a few round trips, not one per file, and what it was told
// ahead is never older than our own changes.
func TestLanesScan(t *testing.T) {
	r := newLaneRig(t, true)
	ctx := context.Background()
	dir := r.make(9, r.root, "d")
	const n = 200
	for i := 0; i < n; i += 50 {
		var ops []drive.Operation
		for j := i; j < i+50; j++ {
			ops = append(ops, drive.Operation{Kind: "create", Path: fmt.Sprintf("/d/f%03d", j), Mode: 0600, Data: make([]byte, j)})
		}
		body, _ := json.Marshal(map[string]any{"id": fmt.Sprintf("%032x", i+1), "expectedRevision": r.revision(), "ops": ops})
		rec := httptest.NewRecorder()
		r.store.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/mutations", bytes.NewReader(body)))
		if rec.Code != 200 {
			t.Fatal(rec.Code, rec.Body)
		}
	}
	var asked atomic.Int32
	count := func(*http.Request) { asked.Add(1) }
	r.before.Store(&count)
	r.do(16, 0, append(handleArg(dir), rpcWords(0, 0, 0, 0, 8192)...))
	handles := make([][]byte, n)
	for i := range handles {
		handles[i] = bytes.Clone(r.do(3, 0, named(dir, fmt.Sprintf("f%03d", i)))[32:64])
	}
	if got := asked.Load(); got > 12 {
		t.Error("requests for a listing and the names in it:", got)
	}
	expire := func() {
		r.backend.scans.mu.Lock()
		for _, f := range r.backend.scans.folders {
			f.asked = f.asked.Add(-scanAge)
		}
		r.backend.scans.mu.Unlock()
	}
	scan := func(change int, size0 uint64) {
		t.Helper()
		for i, h := range handles {
			want := uint64(i)
			if i == change {
				want = size0
			}
			if got := size(r.do(1, 0, handleArg(h))); got != want {
				t.Fatal("file", i, "has", got, "not", want)
			}
		}
	}
	expire()
	asked.Store(0)
	scan(-1, 0)
	if got := asked.Load(); got > 8 {
		t.Error("requests for the details of 200 files:", got)
	}
	// Our own change shows at once, in the middle of a scan.
	expire()
	for i := range 20 {
		r.do(1, 0, handleArg(handles[i]))
	}
	r.do(7, 0, writeArg(handles[30], 0, make([]byte, 5000)))
	scan(30, 5000)
	// The batch leaves the server, then a write to one of its files is confirmed.
	expire()
	var once sync.Once
	seen, gate := make(chan struct{}), make(chan struct{})
	hold := func(q *http.Request) {
		if q.URL.Path == "/v1/list" {
			once.Do(func() { close(seen); <-gate })
		}
	}
	r.after.Store(&hold)
	r.do(1, 0, handleArg(handles[28]))
	question := r.conn.send(r.call(1, handleArg(handles[29])))
	<-seen
	r.do(7, 0, writeArg(handles[30], 0, make([]byte, 7000)))
	close(gate)
	if got := size(r.conn.wait(question)); got != 29 {
		t.Fatal(got)
	}
	if got := size(r.do(1, 0, handleArg(handles[30]))); got != 7000 {
		t.Fatal("a scan hid our own write", got)
	}
	r.after.Store(nil)
	// Another device writes after the batch. A scan may tell the older size once
	// within scanAge, the next question must not.
	expire()
	r.do(1, 0, handleArg(handles[40]))
	r.do(1, 0, handleArg(handles[41]))
	rev, err := r.other.Revision(ctx)
	r.must(err)
	r.must(r.other.Apply(ctx, rev, drive.Operation{Kind: "write", Path: "/d/f042", Data: make([]byte, 900)}))
	r.do(1, 0, handleArg(handles[42]))
	if got := size(r.do(1, 0, handleArg(handles[42]))); got != 900 {
		t.Error("a second question got the older answer", got)
	}
	r.must(r.other.Apply(ctx, rev+1, drive.Operation{Kind: "write", Path: "/d/f043", Data: make([]byte, 900)}))
	expire()
	if got := size(r.do(1, 0, handleArg(handles[43]))); got != 900 {
		t.Error("an answer outlived its limit", got)
	}
	r.must(r.other.Apply(ctx, rev+2, drive.Operation{Kind: "unlink", Path: "/d/f050"}))
	expire()
	r.do(1, 70, handleArg(handles[50]))
	r.do(12, 0, named(dir, "f051"))
	r.do(1, 70, handleArg(handles[51]))
	r.do(3, 2, named(dir, "f051"))
}

// The first question after a save is answered from the save. The second one, a
// late one, and one after another device's change that ours met, are not.
func TestLanesConfirmed(t *testing.T) {
	r := newLaneRig(t, true)
	ctx := context.Background()
	f, g := r.make(8, r.root, "f"), r.make(8, r.root, "g")
	theirs := func(size int) {
		t.Helper()
		rev, err := r.other.Revision(ctx)
		r.must(err)
		r.must(r.other.Apply(ctx, rev, drive.Operation{Kind: "write", Path: "/f", Data: make([]byte, size)}))
	}
	var stats atomic.Int32
	count := func(q *http.Request) {
		if q.URL.Path == "/v1/stat" {
			stats.Add(1)
		}
	}
	r.before.Store(&count)
	r.do(7, 0, writeArg(f, 0, make([]byte, 10)))
	if got := size(r.do(1, 0, handleArg(f))); got != 10 || stats.Load() != 0 {
		t.Error("asked for what the save had told", got, stats.Load())
	}
	theirs(20)
	if got := size(r.do(1, 0, handleArg(f))); got != 20 {
		t.Error("the second question got the first answer", got)
	}
	r.do(7, 0, writeArg(f, 0, make([]byte, 30)))
	theirs(40)
	r.do(7, 0, writeArg(g, 0, make([]byte, 5))) // refused at first, so ours are no longer known
	if got := size(r.do(1, 0, handleArg(f))); got != 40 {
		t.Error("another device's change was hidden", got)
	}
	r.do(7, 0, writeArg(f, 0, make([]byte, 50)))
	theirs(60)
	time.Sleep(confirmedAge)
	if got := size(r.do(1, 0, handleArg(f))); got != 60 {
		t.Error("an answer outlived its limit", got)
	}
}

// A removal waits for the write before it, although its folder is next in turn.
func TestLanesRemoveAfterWrite(t *testing.T) {
	r := newLaneRig(t, true)
	dir, big := r.make(9, r.root, "d"), r.make(8, r.root, "big")
	var files [][]byte
	for i := range 6 {
		files = append(files, r.make(8, dir, fmt.Sprint("f", i)))
	}
	for _, f := range files { // served after their folder
		r.do(7, 0, writeArg(f, 0, []byte("a")))
	}
	entered, release := r.hold(posted)
	xids := []uint32{r.conn.send(r.call(7, writeArg(big, 0, []byte("big"))))}
	<-entered
	for i, f := range files {
		xids = append(xids, r.conn.send(r.call(7, writeArg(f, 1, []byte("b")))), r.conn.send(r.call(12, named(dir, fmt.Sprint("f", i)))))
	}
	time.Sleep(50 * time.Millisecond) // all of them wait now
	r.before.Store(nil)
	release()
	for i, xid := range xids {
		if code := status(r.conn.wait(xid)); code != 0 {
			t.Error("call", i, "status", code)
		}
	}
}
