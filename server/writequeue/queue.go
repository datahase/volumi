// Package writequeue stores ordered pending drive mutations in an exclusively
// owned directory. Append syncs locally; it does not imply remote acceptance.
// The producer must use globally unique IDs and call Ack only after checking
// the exact remote digest, ID and revision and any required stability barrier.
// Only outstanding requests participate in local duplicate detection. A
// remote receipt remains authoritative after Ack or an ambiguous outcome.
//
// Recovery assumes a private stable directory, one cooperating owner, fsync
// and same-directory atomic rename. A process crash leaves the old or new
// cursor. Detectable corruption fails closed. This is not protection against
// malicious same-user changes, whole-directory rollback or a lying device.
package writequeue

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"volumi.local/server/drive"
)

var (
	ErrCorrupt   = errors.New("write queue: invalid or unsafe storage")
	ErrFull      = errors.New("write queue: capacity exhausted")
	ErrConflict  = errors.New("write queue: wrong revision, ID or head")
	ErrUncertain = errors.New("write queue: reopen and verify state before proceeding")
	ErrBusy      = errors.New("write queue: directory already in use")
)

const (
	frameHeader = 4 + sha256.Size
	maxBody     = 8 << 20
	maxState    = 4096
	maxPending  = 65536
)

type digest [sha256.Size]byte

// Prev is the digest immediately before the head. Tip is the last frame.
// Next is the revision after the tail, even after the queue drains.
type cursor struct {
	Format    int
	Workspace string
	// A private scratch name binds even an incomplete cursor write to this
	// queue. Recovery never truncates an unrecognized file.
	Scratch            [16]byte
	Limit, Start, Used int64
	Next               uint64
	Prev, Tip          digest
	// Format 2 only. Remote is the server revision holding every released
	// frame. Batch is the one transaction that may already have landed.
	Remote uint64 `json:",omitempty"`
	Batch  *Batch `json:",omitempty"`
}

// Batch names the exact server transaction composed from the oldest Count
// frames. It is durable before the first byte is sent, so a lost reply can
// always be matched to one receipt.
type Batch struct {
	Count      int
	ID, Digest string
}

func (c cursor) stage() string { return "state.next-" + hex.EncodeToString(c.Scratch[:]) }

type record struct {
	id   string
	rev  uint64
	size int64
	sum  digest
}

type Queue struct {
	// pub serializes cursor publication and is taken before mu, which guards
	// memory only. Stage can therefore run while an earlier sync is in flight.
	pub, mu   sync.Mutex
	dir, data *os.File
	current   os.FileInfo
	state     cursor // last durable cursor, changed only under both locks
	tail      cursor // state plus staged frames, minus released ones
	held      int64  // released bytes that the durable cursor still covers
	records   []record
	ids       map[string]record
	frozen    bool
	gate      func() (func(), error)
	// Tests interrupt the real persistence path between syscalls.
	fault func(string) error
}

func (q *Queue) step(name string) error {
	if q.fault != nil {
		return q.fault(name)
	}
	return nil
}

func owned(info os.FileInfo, dir bool) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) {
		return false
	}
	if dir {
		return info.IsDir() && info.Mode().Perm() == 0700
	}
	return info.Mode().IsRegular() && info.Mode().Perm() == 0600 && st.Nlink == 1
}

func checked(file *os.File, dir bool) error {
	held, err := file.Stat()
	if err != nil {
		return err
	}
	info, err := os.Lstat(file.Name())
	if err != nil || !owned(info, dir) || !os.SameFile(info, held) {
		return ErrCorrupt
	}
	return nil
}

func safeFile(path string, flags int) (*os.File, error) {
	f, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	if err = checked(f, false); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Open creates a missing final directory or opens a private 0700 directory.
// maxBytes is the maximum on-disk ring length including frame overhead, plus
// at most two small cursor files outside the ring. Existing limits are pinned.
func Open(dir, workspace string, maxBytes int64) (*Queue, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" || !validID(workspace) || maxBytes <= 0 || maxBytes > 1<<50 {
		return nil, ErrCorrupt
	}
	parent := filepath.Dir(dir)
	if resolved, err := filepath.EvalSymlinks(parent); err != nil || resolved != parent {
		return nil, ErrCorrupt
	}
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return nil, err
	}
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	q := &Queue{dir: d, ids: make(map[string]record), state: cursor{Format: 1, Workspace: workspace, Limit: maxBytes}}
	ready := false
	defer func() {
		if !ready {
			q.Close()
		}
	}()
	if err = checked(d, true); err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(ErrBusy, err)
	}
	names, err := d.Readdirnames(4)
	if err != nil && err != io.EOF {
		return nil, err
	}
	fresh := len(names) == 0
	var staged string
	for _, name := range names {
		if name != "state" && name != "data" {
			if staged != "" || !strings.HasPrefix(name, "state.next-") {
				return nil, ErrCorrupt
			}
			staged = name
		}
		info, e := os.Lstat(filepath.Join(dir, name))
		if e != nil || !owned(info, false) || (name == "data" && info.Size() > maxBytes) || (name != "data" && info.Size() > maxState) {
			return nil, ErrCorrupt
		}
	}
	flags := os.O_RDWR
	if fresh {
		if _, err = rand.Read(q.state.Scratch[:]); err != nil {
			return nil, err
		}
		flags |= os.O_CREATE | os.O_EXCL
	}
	q.data, err = safeFile(filepath.Join(dir, "data"), flags)
	if err != nil {
		return nil, err
	}
	if fresh {
		if err = q.data.Sync(); err != nil {
			return nil, err
		}
		if err = q.publish(q.state); err != nil {
			return nil, err
		}
	} else {
		if err = q.recover(); err != nil {
			return nil, err
		}
		if staged != "" && staged != q.state.stage() {
			return nil, ErrCorrupt
		}
		// Fence even a prior rename whose directory sync did not complete before
		// exit. Never reuse acknowledged ranges before the cursor is durable.
		if err = d.Sync(); err != nil {
			return nil, err
		}
	}
	p, err := os.Open(parent)
	if err != nil {
		return nil, err
	}
	if err = errors.Join(p.Sync(), p.Close()); err != nil {
		return nil, err
	}
	q.tail = q.state
	ready = true
	return q, nil
}

func validID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func encode(m drive.Mutation) ([]byte, error) {
	if !validID(m.ID) || m.ExpectedRevision == math.MaxUint64 || len(m.Ops) == 0 || len(m.Ops) > 64 {
		return nil, ErrConflict
	}
	size := 0
	for _, op := range m.Ops {
		for _, s := range []string{op.Kind, op.Path, op.To, op.Target, op.Key} {
			if len(s) > 4096 || !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
				return nil, ErrConflict
			}
		}
		if len(op.Data) > maxBody-size || len(op.CreateVerifier) > 8 {
			return nil, ErrFull
		}
		size += len(op.Data)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxBody {
		return nil, ErrFull
	}
	return raw, nil
}

func chain(prev digest, body []byte) (sum digest) {
	h := sha256.New()
	h.Write(prev[:])
	h.Write(body)
	h.Sum(sum[:0])
	return
}

func (q *Queue) usable() error {
	if q.dir == nil {
		return os.ErrClosed
	}
	if q.frozen {
		return ErrUncertain
	}
	if err := checked(q.dir, true); err != nil {
		return err
	}
	return checked(q.data, false)
}

// The caller holds both locks, so no publication is in progress.
func (q *Queue) check() error {
	if err := q.usable(); err != nil {
		return err
	}
	f, err := os.Lstat(filepath.Join(q.dir.Name(), "state"))
	if err != nil || !owned(f, false) || !os.SameFile(f, q.current) || f.Size() != q.current.Size() || f.ModTime() != q.current.ModTime() {
		return ErrCorrupt
	}
	return nil
}

func (q *Queue) publish(next cursor) error {
	body, err := json.Marshal(next)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(body)
	stage := filepath.Join(q.dir.Name(), next.stage())
	path := filepath.Join(q.dir.Name(), "state")
	f, err := safeFile(stage, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return err
	}
	if _, err = f.WriteAt(append(sum[:], body...), 0); err == nil {
		err = f.Truncate(int64(len(body) + len(sum)))
	}
	if err == nil {
		err = q.step("cursor-written")
	}
	if err == nil {
		err = barrier(f)
	}
	info, statErr := f.Stat()
	if err = errors.Join(err, statErr, f.Close()); err != nil {
		return err
	}
	if err = q.step("cursor-synced"); err != nil {
		return err
	}
	if err = os.Rename(stage, path); err != nil {
		return err
	}
	if err = q.step("cursor-renamed"); err != nil {
		return err
	}
	// A full device flush. The barriers before it fixed the order.
	if err = q.dir.Sync(); err != nil {
		return err
	}
	if err = q.step("directory-synced"); err != nil {
		return err
	}
	q.mu.Lock()
	q.current = info
	q.state = next
	q.mu.Unlock()
	return nil
}

func (c cursor) known() bool {
	if c.Format == 1 {
		return c.Remote == 0 && c.Batch == nil
	}
	return c.Format == 2 && (c.Batch == nil || c.Batch.valid())
}

func (b Batch) valid() bool {
	raw, err := hex.DecodeString(b.Digest)
	return validID(b.ID) && err == nil && len(raw) == sha256.Size && b.Count > 0 && b.Count <= maxPending
}

func readState(dir string) (s cursor, info os.FileInfo, err error) {
	f, err := safeFile(filepath.Join(dir, "state"), os.O_RDONLY)
	if err != nil {
		return s, nil, err
	}
	defer f.Close()
	if info, err = f.Stat(); err != nil {
		return s, nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxState+1))
	if err != nil || len(raw) <= sha256.Size || len(raw) > maxState {
		return s, nil, ErrCorrupt
	}
	body := raw[sha256.Size:]
	sum := sha256.Sum256(body)
	if !bytes.Equal(sum[:], raw[:sha256.Size]) || json.Unmarshal(body, &s) != nil || !s.known() {
		return s, nil, ErrCorrupt
	}
	return s, info, nil
}

// Tip is the revision after the last recoverable frame of a queue that nobody
// has open. Open still has to verify the frames themselves.
func Tip(dir string) (uint64, error) {
	s, _, err := readState(dir)
	return s.Next, err
}

func (q *Queue) recover() error {
	s, info, err := readState(q.dir.Name())
	if err != nil {
		return err
	}
	q.current = info
	if s.Scratch == [16]byte{} || s.Workspace != q.state.Workspace || s.Limit != q.state.Limit ||
		s.Start < 0 || s.Start >= s.Limit || s.Used < 0 || s.Used > s.Limit {
		return ErrCorrupt
	}
	q.state = s
	prev := s.Prev
	var rev uint64
	for used := int64(0); used < s.Used; {
		m, r, err := q.read(s, used, prev)
		if err != nil {
			return err
		}
		if _, exists := q.ids[m.ID]; exists || len(q.records) >= maxPending || (used != 0 && r.rev != rev) {
			return ErrCorrupt
		}
		q.ids[m.ID] = r
		q.records = append(q.records, r)
		prev, rev = r.sum, r.rev+1
		used += r.size
	}
	if prev != s.Tip || (s.Used != 0 && rev != s.Next) || (s.Batch != nil && s.Batch.Count > len(q.records)) {
		return ErrCorrupt
	}
	return nil
}

func (q *Queue) ring(c cursor, offset int64, b []byte, write bool) error {
	pos := (c.Start + offset) % c.Limit
	for len(b) > 0 {
		n := min(int64(len(b)), c.Limit-pos)
		if write {
			if _, err := q.data.WriteAt(b[:n], pos); err != nil {
				return err
			}
			if err := q.step("data-written"); err != nil {
				return err
			}
		} else if _, err := q.data.ReadAt(b[:n], pos); err != nil {
			return errors.Join(ErrCorrupt, err)
		}
		b = b[n:]
		pos = 0
	}
	return nil
}

func (q *Queue) read(c cursor, offset int64, prev digest) (m drive.Mutation, r record, err error) {
	var header [frameHeader]byte
	if offset+frameHeader > c.Used {
		return m, r, ErrCorrupt
	}
	if err = q.ring(c, offset, header[:], false); err != nil {
		return
	}
	n := int64(binary.BigEndian.Uint32(header[:]))
	if n <= 0 || n > maxBody || offset+frameHeader+n > c.Used {
		return m, r, ErrCorrupt
	}
	body := make([]byte, n)
	if err = q.ring(c, offset+frameHeader, body, false); err != nil {
		return
	}
	sum := chain(prev, body)
	if !bytes.Equal(sum[:], header[4:]) || json.Unmarshal(body, &m) != nil {
		return m, r, ErrCorrupt
	}
	canonical, e := encode(m)
	if e != nil || !bytes.Equal(body, canonical) {
		return m, r, ErrCorrupt
	}
	return m, record{m.ID, m.ExpectedRevision, n + frameHeader, sum}, nil
}

// The caller holds mu.
func (q *Queue) freeze(err error) error {
	q.frozen = true
	return errors.Join(ErrUncertain, err)
}

// Append returns nil only after both the data and its cursor have synced.
// Identical pending requests deduplicate without extending the queue.
func (q *Queue) Append(m drive.Mutation) error {
	if err := q.Stage(m); err != nil {
		return err
	}
	return q.Commit()
}

// Stage orders a frame without syncing it. Nothing may be acknowledged to a
// caller, or sent to a server, until a later Commit or Mark returns nil.
func (q *Queue) Stage(m drive.Mutation) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.usable(); err != nil {
		return err
	}
	body, err := encode(m)
	if err != nil {
		return err
	}
	if prior, ok := q.ids[m.ID]; ok {
		if prior.rev != m.ExpectedRevision {
			return ErrConflict
		}
		var offset int64
		prev := q.tail.Prev
		for _, r := range q.records {
			if r == prior {
				_, saved, e := q.read(q.tail, offset, prev)
				if e != nil || saved != r {
					return ErrCorrupt
				}
				if chain(prev, body) != r.sum {
					return ErrConflict
				}
				return nil
			}
			prev = r.sum
			offset += r.size
		}
		return ErrCorrupt
	}
	s := q.tail
	if m.ExpectedRevision < s.Next || (s.Used > 0 && m.ExpectedRevision != s.Next) {
		return ErrConflict
	}
	n := int64(frameHeader + len(body))
	if n > s.Limit-s.Used-q.held || len(q.records) >= maxPending {
		return ErrFull
	}
	frame := make([]byte, n)
	binary.BigEndian.PutUint32(frame, uint32(len(body)))
	sum := chain(s.Tip, body)
	copy(frame[4:], sum[:])
	copy(frame[frameHeader:], body)
	if err = q.ring(s, s.Used, frame, true); err != nil {
		return q.freeze(err)
	}
	s.Used += n
	s.Tip = sum
	s.Next = m.ExpectedRevision + 1
	q.tail = s
	r := record{m.ID, m.ExpectedRevision, n, sum}
	q.records = append(q.records, r)
	q.ids[m.ID] = r
	return nil
}

// Commit makes every frame staged before the call recoverable. Concurrent
// callers share one sync.
func (q *Queue) Commit() error {
	q.pub.Lock()
	defer q.pub.Unlock()
	return q.commit(nil)
}

func (q *Queue) commit(batch *Batch) error {
	open := func() {}
	if q.gate != nil {
		var err error
		if open, err = q.gate(); err != nil {
			return err
		}
	}
	q.mu.Lock()
	open() // frames staged from here on belong to the next commit
	if err := q.check(); err != nil {
		q.mu.Unlock()
		return err
	}
	next, held, dirty := q.tail, q.held, q.tail.Tip != q.state.Tip
	if batch != nil {
		if next.Format == 1 {
			next.Format, next.Remote = 2, q.base()
		}
		next.Batch = batch
	}
	q.mu.Unlock()
	if !dirty && batch == nil && held == 0 {
		return nil
	}
	var err error
	if dirty {
		if err = barrier(q.data); err == nil {
			err = q.step("data-synced")
		}
	}
	if err == nil {
		err = q.publish(next)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if err != nil {
		return q.freeze(err)
	}
	q.held -= held
	q.tail.Format, q.tail.Remote, q.tail.Batch = next.Format, next.Remote, next.Batch
	return nil
}

// Gate is called before a commit chooses its frames, and may wait until the
// caller has written what must exist before they do. It returns the unlock.
func (q *Queue) Gate(gate func() (func(), error)) {
	q.pub.Lock()
	defer q.pub.Unlock()
	q.gate = gate
}

func (q *Queue) base() uint64 {
	if len(q.records) > 0 {
		return q.records[0].rev
	}
	return q.tail.Next
}

// Mark durably records the batch about to be sent, together with every staged
// frame. Only one batch can be outstanding.
func (q *Queue) Mark(b Batch) error {
	q.pub.Lock()
	defer q.pub.Unlock()
	q.mu.Lock()
	ok := b.valid() && b.Count <= len(q.records) && q.tail.Batch == nil
	q.mu.Unlock()
	if !ok {
		return ErrConflict
	}
	return q.commit(&b)
}

// Remote returns the server revision that holds every released frame, and the
// batch that may have landed after it. Before the first batch, frames and
// server revisions correspond one to one.
func (q *Queue) Remote() (uint64, *Batch) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.tail.Format == 1 {
		return q.base(), nil
	}
	return q.tail.Remote, q.tail.Batch
}

// AckBatch releases exactly the marked frames after the server's receipt and
// readback were verified, and advances the remote revision by one. The next
// publication persists it. A crash before that finds the batch still marked,
// which is the lost reply case: the same receipt releases it again. Only one
// batch is ever in that position, because Mark publishes.
func (q *Queue) AckBatch(id string) error {
	q.pub.Lock()
	defer q.pub.Unlock()
	q.mu.Lock()
	b := q.tail.Batch
	if err := q.check(); err != nil || b == nil || b.ID != id {
		q.mu.Unlock()
		return errors.Join(ErrConflict, err)
	}
	q.drop(b.Count)
	q.tail.Remote++
	q.tail.Batch = nil
	publish := len(q.records) == 0 || q.held > q.tail.Limit/4
	q.mu.Unlock()
	if publish {
		return q.commit(nil)
	}
	return nil
}

// drop releases the oldest records in memory. Their space is reusable only
// after a cursor that no longer refers to them is durable.
func (q *Queue) drop(count int) {
	var size int64
	for i := range q.records[:count] {
		size += q.records[i].size
		q.tail.Prev = q.records[i].sum
		delete(q.ids, q.records[i].id)
		q.records[i] = record{}
	}
	q.records = q.records[count:]
	q.tail.Start = (q.tail.Start + size) % q.tail.Limit
	q.tail.Used -= size
	q.held += size
}

// Peek returns verified copies of the oldest frames, at least one if any
// exists, stopping at limit frames or once maxBytes framed bytes are exceeded.
func (q *Queue) Peek(limit int, maxBytes int64) ([]drive.Mutation, error) {
	q.pub.Lock()
	defer q.pub.Unlock()
	q.mu.Lock()
	err := q.check()
	c, records := q.tail, q.records[:min(limit, len(q.records))]
	q.mu.Unlock()
	if err != nil {
		return nil, err
	}
	// Stage only writes past c.Used, and release needs pub.
	var out []drive.Mutation
	var offset int64
	prev := c.Prev
	for _, want := range records {
		if len(out) > 0 && offset+want.size > maxBytes {
			break
		}
		m, got, err := q.read(c, offset, prev)
		if err != nil || got != want {
			return nil, errors.Join(ErrCorrupt, err)
		}
		out = append(out, m)
		offset, prev = offset+got.size, got.sum
	}
	return out, nil
}

func (q *Queue) head() (drive.Mutation, bool, error) {
	if err := q.check(); err != nil {
		return drive.Mutation{}, false, err
	}
	if len(q.records) == 0 {
		return drive.Mutation{}, false, nil
	}
	m, r, err := q.read(q.tail, 0, q.tail.Prev)
	if err != nil || r != q.records[0] {
		return drive.Mutation{}, false, ErrCorrupt
	}
	return m, true, nil
}

// Head returns a detached copy of the exact wire mutation.
func (q *Queue) Head() (drive.Mutation, bool, error) {
	q.pub.Lock()
	defer q.pub.Unlock()
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.head()
}

// Ack releases only the oldest confirmed mutation. On failure the caller
// must not assume the mutation is gone. Reopen and check the remote receipt.
func (q *Queue) Ack(id string) error {
	q.pub.Lock()
	defer q.pub.Unlock()
	q.mu.Lock()
	m, ok, err := q.head()
	if err == nil && (!ok || m.ID != id || q.tail.Format != 1) {
		err = ErrConflict
	}
	if err == nil {
		q.drop(1)
	}
	q.mu.Unlock()
	if err != nil {
		return err
	}
	return q.commit(nil)
}

// Bytes counts framed bytes that are staged or durable and not yet released.
// It is neither filesystem allocation nor a sync or remote status indicator.
func (q *Queue) Bytes() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.tail.Used
}

func (q *Queue) Close() error {
	q.pub.Lock()
	defer q.pub.Unlock()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.dir == nil {
		return nil
	}
	var err error
	if q.data != nil {
		err = q.data.Close()
	}
	err = errors.Join(err, q.dir.Close())
	q.dir = nil
	q.data = nil
	return err
}

// Pending returns a bounded, verified copy of the live FIFO for rebuilding
// an isolated working set. Never return a partial view on corrupt input.
func (q *Queue) Pending(limit int) ([]drive.Mutation, uint64, error) {
	q.pub.Lock()
	defer q.pub.Unlock()
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.check(); err != nil {
		return nil, 0, err
	}
	if len(q.records) > limit {
		return nil, 0, ErrFull
	}
	var offset int64
	prev := q.tail.Prev
	out := make([]drive.Mutation, 0, len(q.records))
	for _, want := range q.records {
		m, got, err := q.read(q.tail, offset, prev)
		if err != nil || got != want {
			return nil, 0, errors.Join(ErrCorrupt, err)
		}
		out = append(out, m)
		prev = got.sum
		offset += got.size
	}
	if offset != q.tail.Used || prev != q.tail.Tip {
		return nil, 0, ErrCorrupt
	}
	return out, q.tail.Next, nil
}
