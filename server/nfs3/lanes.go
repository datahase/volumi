package nfs3

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"time"
)

// macOS sends everything for a mount over one connection. Answering in arrival
// order puts each question, and each change to another file, behind an upload
// that can take minutes, while a soft mount gives up after about 30 seconds.
//
// With lanes the connection is read ahead, within laneBytes and laneCalls.
// Questions run beside the changes, a few at a time. Changes still go to the
// server one by one, but files take turns. NFSv3 lets a server answer calls that
// wait at the same time in any order. Volumi promises more: calls for one file,
// or changes in one folder, keep their arrival order, a read waits for earlier
// changes to its file, and no answer is older than a change already confirmed.
const (
	laneBytes = 64 << 20
	laneCalls = 2048
	laneLooks = 6         // the client opens 8 connections and one carries the changes
	laneBatch = 256 << 10 // bytes of one file sent as one change, as the serial reader joined
	// A question waits on the network behind the change on its way. So changes are
	// short, at some cost in upload speed, while somebody looks at other files.
	laneShort  = 64 << 10
	laneBrowse = time.Second
)

// EnableLanes is for a strict mount shared with other devices. Call it before Serve.
func (s *RPC) EnableLanes(b *DriveBackend) {
	b.enableLanes()
	s.lanes = b
}

// LaneTiming is measured from the arrival of a call to its reply.
type LaneTiming struct {
	Looks, Repeated, Changes  uint64
	LookMaxMS, ChangeMaxMS    int64
	PeakBytes, PeakCalls      int
	LookTotalMS, ChangeTotalM int64
}

func (s *RPC) LaneTiming() LaneTiming {
	s.laneMu.Lock()
	defer s.laneMu.Unlock()
	return s.laneStats
}

type laneCall struct {
	record []byte
	keys   []string // file handles it depends on, none for a barrier
	proc   uint32
	at     time.Time
}

func (c *laneCall) shares(keys []string) bool {
	return slices.ContainsFunc(c.keys, func(k string) bool { return slices.Contains(keys, k) })
}

type lanes struct {
	rpc     *RPC
	conn    net.Conn
	session *rpcSession
	writing sync.Mutex

	mu      sync.Mutex
	changed *sync.Cond
	waiting []*laneCall // changes, and reads that follow one, oldest first
	running []*laneCall
	served  map[string]uint64 // turn in which a file was last served
	turn    uint64
	browsed time.Time // last question about a file that no waiting change touches
	bytes   int
	calls   int
	closed  bool
}

// asks reports a call that changes nothing.
func asks(proc uint32) bool { return proc == 1 || proc >= 3 && proc <= 6 || proc >= 16 && proc <= 20 }

// parse finds out what a call depends on. Anything unusual becomes a barrier,
// and answerSession then judges it.
func (l *lanes) parse(record []byte) *laneCall {
	c := &laneCall{record: record, at: time.Now()}
	d := rpcCursor(record)
	if len(d) < 24 || binary.BigEndian.Uint32(d[12:]) != rpcNFS {
		return c
	}
	proc := binary.BigEndian.Uint32(d[20:])
	d = d[24:]
	for range 2 {
		if _, ok := d.word(); !ok {
			return c
		}
		if _, ok := d.opaque(400); !ok {
			return c
		}
	}
	handle, ok := d.opaque(64)
	if !ok || proc > 21 {
		return c
	}
	keys := []string{string(handle)}
	also := func(dir, name []byte) { // the file behind a name keeps its order as well
		if h := l.rpc.lanes.handleOf(string(dir), string(name)); h != "" {
			keys = append(keys, h)
		}
	}
	switch proc {
	case 12, 14:
		name, _ := d.opaque(255)
		also(handle, name)
		if proc == 14 {
			dir, _ := d.opaque(64)
			name, ok = d.opaque(255)
			keys = append(keys, string(dir))
			also(dir, name)
		}
	case 15:
		var dir []byte
		dir, ok = d.opaque(64)
		keys = append(keys, string(dir))
	}
	if ok {
		c.proc, c.keys = proc, keys
	}
	return c
}

func (s *RPC) serveLanes(ctx context.Context, conn net.Conn) error {
	l := &lanes{rpc: s, conn: conn, session: new(rpcSession), served: map[string]uint64{}}
	l.changed = sync.NewCond(&l.mu)
	var work sync.WaitGroup
	work.Add(1)
	go func() { defer work.Done(); l.changes(ctx) }()
	slots := make(chan struct{}, laneLooks)
	in := bufio.NewReaderSize(conn, 256<<10)
	err := l.read(ctx, in, func(c *laneCall) {
		work.Add(1)
		go func() {
			defer work.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			if !l.gone() {
				l.look(ctx, c)
			}
			l.done(c)
		}()
	})
	// What has not started was never answered. macOS sends it again on its next
	// connection. A change on its way ends first, so its reply is remembered.
	l.mu.Lock()
	l.closed = true
	l.changed.Broadcast()
	l.mu.Unlock()
	work.Wait()
	return err
}

func (l *lanes) gone() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

func (l *lanes) read(ctx context.Context, in *bufio.Reader, look func(*laneCall)) error {
	for {
		l.mu.Lock()
		for !l.closed && l.calls > 0 && (l.bytes >= laneBytes || l.calls >= laneCalls) {
			l.changed.Wait()
		}
		closed := l.closed
		l.mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if closed {
			return net.ErrClosed
		}
		if err := l.conn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
			return err
		}
		if _, err := in.Peek(1); err != nil {
			l.mu.Lock()
			busy := l.calls > 0
			l.mu.Unlock()
			if errors.Is(err, os.ErrDeadlineExceeded) && busy && ctx.Err() == nil {
				continue // the client is quiet because it waits for us
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err == io.EOF {
				return nil
			}
			return err
		}
		if err := l.conn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
			return err
		}
		record, err := rpcRead(in)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if len(record) < 4 {
			return errors.New("short RPC record")
		}
		c := l.parse(record)
		l.mu.Lock()
		l.calls++
		l.bytes += len(record)
		aside := c.keys != nil && asks(c.proc) && l.rpc.open.Load()
		if aside && c.proc == 6 {
			follows := func(o *laneCall) bool { return o.keys == nil || !asks(o.proc) && o.shares(c.keys) }
			aside = !slices.ContainsFunc(l.waiting, follows) && !slices.ContainsFunc(l.running, follows)
		}
		if aside && !slices.ContainsFunc(l.waiting, func(o *laneCall) bool { return o.shares(c.keys) }) {
			l.browsed = c.at
		}
		if !aside {
			l.waiting = append(l.waiting, c)
			l.changed.Broadcast()
		}
		bytes, calls := l.bytes, l.calls
		l.mu.Unlock()
		l.rpc.laneMu.Lock()
		st := &l.rpc.laneStats
		st.PeakBytes, st.PeakCalls = max(st.PeakBytes, bytes), max(st.PeakCalls, calls)
		l.rpc.laneMu.Unlock()
		if aside {
			look(c)
		}
	}
}

func (l *lanes) done(calls ...*laneCall) {
	l.mu.Lock()
	for _, c := range calls {
		l.calls--
		l.bytes -= len(c.record)
	}
	l.changed.Broadcast()
	l.mu.Unlock()
	l.rpc.laneMu.Lock()
	defer l.rpc.laneMu.Unlock()
	st := &l.rpc.laneStats
	for _, c := range calls {
		took := time.Since(c.at).Milliseconds()
		if asks(c.proc) {
			st.Looks++
			st.LookMaxMS, st.LookTotalMS = max(st.LookMaxMS, took), st.LookTotalMS+took
		} else {
			st.Changes++
			st.ChangeMaxMS, st.ChangeTotalM = max(st.ChangeMaxMS, took), st.ChangeTotalM+took
		}
	}
}

// send writes one reply. With valid it checks, once nothing can get in between,
// that the answer is still current, and reports false if it is not.
func (l *lanes) send(reply []byte, valid func() bool) bool {
	l.writing.Lock()
	defer l.writing.Unlock()
	if valid != nil && !valid() {
		return false
	}
	if l.conn.SetWriteDeadline(time.Now().Add(15*time.Second)) != nil {
		return true
	}
	if _, err := l.conn.Write(append(rpcWords(uint32(len(reply))|1<<31), reply...)); err != nil {
		l.conn.Close()
	}
	return true
}

// look answers a question beside the changes. After three answers that a change
// overtook it takes a turn between two changes instead.
func (l *lanes) look(ctx context.Context, c *laneCall) {
	b := l.rpc.lanes
	for range 3 {
		k := new(look)
		if !b.beginLook(k) {
			break // names are moving
		}
		reply := l.rpc.answerSession(context.WithValue(ctx, lookKey{}, k), c.record, l.session)
		if l.send(reply, func() bool { return b.currentLook(k) }) {
			return
		}
		l.rpc.laneMu.Lock()
		l.rpc.laneStats.Repeated++
		l.rpc.laneMu.Unlock()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	k := new(look)
	b.beginLook(k)
	l.send(l.rpc.answerSession(context.WithValue(ctx, lookKey{}, k), c.record, l.session), nil)
}

// next picks a change that no earlier one holds back. Every other turn goes to
// the oldest, so that nothing starves. The rest go to the file whose last turn
// is longest ago, so that a long upload cannot keep others waiting.
func (l *lanes) next() int {
	l.turn++
	best := 0
	if l.turn%2 == 0 || l.waiting[0].keys == nil {
		return 0
	}
	held := map[string]bool{}
	for i, c := range l.waiting {
		if c.keys == nil {
			break
		}
		free := !slices.ContainsFunc(c.keys, func(k string) bool { return held[k] })
		for _, k := range c.keys {
			held[k] = true
		}
		if free && l.served[c.keys[0]] < l.served[l.waiting[best].keys[0]] {
			best = i
		}
	}
	return best
}

func (l *lanes) changes(ctx context.Context) {
	for {
		l.mu.Lock()
		for len(l.waiting) == 0 && !l.closed {
			l.changed.Wait()
		}
		if l.closed {
			l.mu.Unlock()
			return
		}
		i := l.next()
		group := []*laneCall{l.waiting[i]}
		if first := group[0]; first.proc == 7 {
			room := laneBatch
			if time.Since(l.browsed) < laneBrowse {
				room = laneShort
			}
			size := func(c *laneCall) int { return len(c.record) - 256 } // about the data
			room -= size(first)
			for _, c := range l.waiting[i+1:] {
				if c.keys == nil {
					break
				}
				if c.shares(first.keys) {
					if room -= size(c); c.proc != 7 || room < 0 {
						break
					}
					group = append(group, c)
				}
			}
		}
		l.running = group
		if len(l.served) > 4096 {
			clear(l.served)
		}
		for _, k := range group[0].keys {
			l.served[k] = l.turn
		}
		l.mu.Unlock()

		var replies [][]byte
		if len(group) > 1 {
			var rest bytes.Buffer
			for _, c := range group[1:] {
				rest.Write(rpcWords(uint32(len(c.record)) | 1<<31))
				rest.Write(c.record)
			}
			ahead := bufio.NewReaderSize(&rest, max(16, rest.Len()))
			ahead.Peek(rest.Len())
			replies = l.rpc.tryBatch(ctx, group[0].record, ahead)
		}
		if len(replies) == 0 {
			replies = [][]byte{l.rpc.answerSession(ctx, group[0].record, l.session)}
		}
		group = group[:len(replies)]
		l.mu.Lock()
		l.running = nil
		l.waiting = slices.DeleteFunc(l.waiting, func(c *laneCall) bool { return slices.Contains(group, c) })
		l.mu.Unlock()
		for _, reply := range replies {
			l.send(reply, nil)
		}
		l.done(group...)
	}
}
