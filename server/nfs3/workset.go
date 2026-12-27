package nfs3

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"path"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
	"volumi.local/server/writequeue"
)

// WorksetBackend serves a bounded Mac-local working set. This helper is the
// NFS server and its synced journal is the stable storage: a FILE_SYNC or
// COMMIT reply, and every namespace reply, means recoverable on this Mac. It
// never means the remote server has the change. Callers must expose
// bridge.LocalStatus separately. DriveBackend remains the strict mode.
//
// Before Attach it asks every caller to retry, so a replacement helper can
// answer the kernel while the journal and the server are still being opened.
type WorksetBackend struct {
	mu        sync.Mutex
	set       *bridge.WorkingSet // read only after ready
	ready     atomic.Bool
	abandoned atomic.Bool
	key       [32]byte
	// Bytes accepted as UNSTABLE and not yet in the journal. A supervised
	// mount also has them in writes. Without that log the verifier changes with
	// each helper.
	unstable map[uint64]*unstableFile
	buffered atomic.Int64    // bytes held in unstable
	blocked  <-chan struct{} // closed when a full journal may have room again
	held     int64           // the sums over unstable
	frames   int
	// deferred leaves the wait for the local sync to the RPC layer, which
	// holds the reply back. Direct callers of Do get durable results.
	deferred bool
	log      *ReplyLog
	began    time.Time
	fetches  map[span]*fetching
	writes   *WriteLog
}

// extent is one written range. The bytes around it are never needed, so a
// write cannot wait for a file that is cold here.
type extent struct {
	off  int
	data []byte
}

func (x extent) end() int { return x.off + len(x.data) }

// unstableFile holds sorted extents that neither touch nor overlap. None are
// left when the journal has them all but the write log could not say so.
type unstableFile struct {
	extents []extent
	mtime   int64
	held    int64 // room kept on the server
	frames  int
}

func (u *unstableFile) size() (n int) {
	for _, x := range u.extents {
		n += len(x.data)
	}
	return n
}
func (u *unstableFile) add(off int, data []byte) {
	end := off + len(data)
	i, _ := slices.BinarySearchFunc(u.extents, off, func(x extent, off int) int { return cmp.Compare(x.end(), off) })
	j := i
	for j < len(u.extents) && u.extents[j].off <= end {
		j++
	}
	if i < j && u.extents[i].off <= off { // the usual append or rewrite
		x := &u.extents[i]
		if j > i+1 && u.extents[j-1].end() > end {
			tail := u.extents[j-1]
			data = append(bytes.Clone(data), tail.data[end-tail.off:]...)
		}
		x.data = append(x.data[:off-x.off], append(bytes.Clone(data), x.data[min(len(x.data), off-x.off+len(data)):]...)...)
		u.extents = slices.Delete(u.extents, i+1, j)
		return
	}
	x := extent{off, bytes.Clone(data)}
	if i < j && u.extents[j-1].end() > end {
		tail := u.extents[j-1]
		x.data = append(x.data, tail.data[end-tail.off:]...)
	}
	u.extents = slices.Replace(u.extents, i, j, x)
}

const (
	jukebox        = 10008 // retry later, nothing was accepted
	maxUnstable    = 64    // files, and extents in one file
	maxBuffered    = 64 << 20
	backpressureMs = 500 // stay below a soft mount's RPC timeout
	refusalMs      = 10  // enough for a refusal without the network. RPC waits for the rest
)

// patience is how long a read waits for a server that does not answer. macOS
// cannot interrupt that wait, so without an end the program hangs, and Finder
// with it. A write never fails for this: its bytes are kept.
var patience = time.Minute

func NewWorksetBackend(set *bridge.WorkingSet) (*WorksetBackend, []byte, error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, nil, err
	}
	b := NewDetachedBackend(key)
	b.Attach(set)
	return b, b.Root(), nil
}

// NewDetachedBackend issues and accepts the handles of every helper that used
// the same key with the same journal. Attach supplies the files.
func NewDetachedBackend(key [32]byte) *WorksetBackend {
	return &WorksetBackend{key: key, began: time.Now(), unstable: map[uint64]*unstableFile{}, fetches: map[span]*fetching{}}
}
func (b *WorksetBackend) Root() []byte { return b.handle(bridge.RootID) }
func (b *WorksetBackend) Attach(set *bridge.WorkingSet) {
	b.set = set
	if b.log != nil {
		set.Gate(b.log.gate)
	}
	for id, u := range b.unstable { // from the write log
		e, err := set.Node(id)
		if err != nil {
			delete(b.unstable, id)
			continue
		}
		b.buffered.Add(int64(u.size()))
		b.promise(u, e, true)
	}
	b.ready.Store(true)
}

// Abandon turns every "retry later" into an I/O error. A kernel client whose
// journal cannot open, or stays full, otherwise retries forever and cannot
// unmount. New writes are refused. What was accepted stays in the journal or in
// the write log, see Leftover. Only a person may choose this.
func (b *WorksetBackend) Abandon() { b.abandoned.Store(true) }

func (b *WorksetBackend) handle(id uint64) []byte {
	h := binary.BigEndian.AppendUint64(nil, id)
	mac := hmac.New(sha256.New, b.key[:])
	mac.Write(h)
	return append(h, mac.Sum(nil)[:24]...)
}

func (b *WorksetBackend) resolve(h []byte) (drive.Entry, uint32) {
	if len(h) != 32 || !hmac.Equal(h, b.handle(binary.BigEndian.Uint64(h))) {
		return drive.Entry{}, 70
	}
	e, err := b.set.Node(binary.BigEndian.Uint64(h))
	if err != nil {
		return drive.Entry{}, 70
	}
	return b.overlay(e), 0
}

func (b *WorksetBackend) overlay(e drive.Entry) drive.Entry {
	if u := b.unstable[e.Inode]; u != nil && len(u.extents) > 0 {
		e.Size = max(e.Size, int64(u.extents[len(u.extents)-1].end()))
		e.ModifiedNs, e.ChangedNs = u.mtime, max(e.ChangedNs, u.mtime)
	}
	return e
}

func worksetStatus(err error) uint32 {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, writequeue.ErrFull), errors.Is(err, bridge.ErrCold), errors.Is(err, bridge.ErrUnreachable):
		return jukebox
	case errors.Is(err, syscall.ENOSPC):
		return 28
	case errors.Is(err, syscall.ENOTEMPTY): // also matches os.ErrExist
		return 66
	case errors.Is(err, os.ErrExist):
		return 17
	case errors.Is(err, os.ErrNotExist):
		return 2
	case errors.Is(err, syscall.ENOTDIR):
		return 20
	case errors.Is(err, syscall.EISDIR):
		return 21
	case errors.Is(err, os.ErrPermission):
		return 13
	case errors.Is(err, os.ErrInvalid):
		return 22
	}
	return 5
}

// durable waits briefly for the publisher when the journal is full. After
// that the client is asked to retry. Nothing is ever dropped to make room.
func (b *WorksetBackend) durable(ctx context.Context, save func() (bridge.MacReceipt, error)) uint32 {
	wait, cancel := context.WithTimeout(ctx, backpressureMs*time.Millisecond)
	defer cancel()
	for {
		progress := b.set.Progress()
		// The change must not become durable before its reply is recorded.
		b.log.hold()
		receipt, err := save()
		if err != nil {
			b.log.release()
		}
		if err == nil && !b.deferred {
			err = b.set.Settle(receipt.Generation)
		}
		if !errors.Is(err, writequeue.ErrFull) {
			return worksetStatus(err)
		}
		if b.set.Status().Offline != nil {
			b.blocked = progress
			return jukebox // waiting here would only hold up everyone else
		}
		select {
		case <-progress:
		case <-wait.Done():
			b.blocked = progress
			return jukebox
		}
	}
}
func (b *WorksetBackend) save(ctx context.Context, e bridge.LocalEdit) uint32 {
	return b.durable(ctx, func() (bridge.MacReceipt, error) { return b.set.StageSave(e) })
}
func (b *WorksetBackend) change(ctx context.Context, op drive.Operation) uint32 {
	return b.durable(ctx, func() (bridge.MacReceipt, error) { return b.set.StageChange(op) })
}

// promise keeps room on the server for one file's unstable bytes, and more if
// they come with it. Without room nothing changes.
func (b *WorksetBackend) promise(u *unstableFile, e drive.Entry, force bool, more ...extent) bool {
	var edits []bridge.LocalEdit
	size := int(e.Size)
	for _, x := range append(slices.Clone(u.extents), more...) {
		size = max(size, x.end())
		for part := range slices.Chunk(x.data, bridge.MaxLocalSave) {
			edits = append(edits, bridge.LocalEdit{Path: e.Path, Offset: x.off, Data: part})
			x.off += len(part)
		}
	}
	return b.hold(u, b.set.WriteCost(size, edits), len(edits), force)
}
func (b *WorksetBackend) hold(u *unstableFile, cost int64, frames int, force bool) bool {
	held, all := b.held-u.held+cost, b.frames-u.frames+frames
	if !b.set.Hold(held, all, force) {
		return false
	}
	b.held, b.frames, u.held, u.frames = held, all, cost, frames
	return true
}

// flush moves one file's unstable bytes into the journal. They stay in
// memory on failure so the client's COMMIT can be retried.
func (b *WorksetBackend) flush(ctx context.Context, id uint64) uint32 {
	u := b.unstable[id]
	if u == nil {
		return 0
	}
	e, err := b.set.Node(id)
	if err != nil { // removed after the write
		b.buffered.Add(-int64(u.size()))
		b.hold(u, 0, 0, true)
		delete(b.unstable, id)
		if b.writes != nil {
			b.writes.sent = b.set.Staged() // the removal may still be lost
		}
		return 0
	}
	b.hold(u, 0, 0, true)                    // for the changes below
	defer func() { b.promise(u, e, true) }() // what is left
	for len(u.extents) > 0 {
		x := &u.extents[0]
		part := x.data[:min(len(x.data), bridge.MaxLocalSave)]
		// Only so that later reads need not wait for this change to arrive.
		b.log.release() // an earlier part of this call. Repeating it changes nothing
		b.fetch(span{id, x.off, len(part), true}, e.Path, backpressureMs*time.Millisecond)
		if code := b.save(ctx, bridge.LocalEdit{Path: e.Path, Offset: x.off, Data: part, Mtime: &u.mtime}); code != 0 {
			return code
		}
		b.buffered.Add(-int64(len(part)))
		if x.off, x.data = x.off+len(part), x.data[len(part):]; len(x.data) == 0 {
			u.extents = u.extents[1:]
		}
	}
	// Before any later change to this file, which the old bytes would undo.
	if err := b.writes.mark(id, b.set.Staged()); err != nil {
		return worksetStatus(err)
	}
	delete(b.unstable, id)
	return 0
}

// flushAll journals early. That is always allowed.
func (b *WorksetBackend) flushAll(ctx context.Context) uint32 {
	for id := range b.unstable {
		if code := b.flush(ctx, id); code != 0 {
			return code
		}
	}
	return 0
}

// full reports whether another try would find the journal as full as the last.
func (b *WorksetBackend) full() bool {
	select {
	case <-b.blocked:
		return false
	default:
		return b.blocked != nil
	}
}

// atOnce makes a change that finds the journal full give up without waiting.
var atOnce = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// idle is how long written bytes wait for the COMMIT that normally follows.
// macOS may send none, and until then nothing would send them to the server.
var idle = 5 * time.Second

// saveIdle journals what was written and then left alone.
func (b *WorksetBackend) saveIdle() {
	if !b.ready.Load() {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.log.release()
	for id, u := range b.unstable {
		if b.full() {
			return
		}
		if time.Now().UnixNano()-u.mtime >= int64(idle) {
			b.flush(atOnce, id) // what fails stays here for the next try
		}
	}
}

// Unsaved is how many accepted bytes are not in the journal yet.
func (b *WorksetBackend) Unsaved() int64 {
	if b == nil {
		return 0
	}
	return b.buffered.Load()
}

// trim empties the write log when the journal durably has all of it. A log
// that grew too long under constant writing is brought to that point.
func (b *WorksetBackend) trim(ctx context.Context) uint32 {
	if b.writes == nil || b.writes.empty() {
		return 0
	}
	if b.writes.end > maxWriteLog {
		if code := b.flushAll(ctx); code != 0 {
			return code
		}
		b.log.release()
		if err := b.set.Settle(b.writes.sent); err != nil {
			return worksetStatus(err)
		}
	}
	if len(b.unstable) == 0 && b.set.Status().Local >= b.writes.sent {
		return worksetStatus(b.writes.clear())
	}
	return 0
}

// span is one fetch from the server, of a range or of what surrounds it.
type span struct {
	id         uint64
	off, count int
	edges      bool
}
type fetching struct {
	done chan struct{}
	err  error
}

// fetch waits only briefly. Every other call waits with it, and the server may
// be busy with a long upload, while macOS ends a call after half a minute. The
// fetch goes on, and a repeated call finds its result or joins it. The set
// itself drops what a later change has overtaken.
func (b *WorksetBackend) fetch(at span, name string, wait time.Duration) error {
	f := b.fetches[at]
	joined := f != nil
	if !joined {
		for old, f := range b.fetches { // whose caller never came back
			select {
			case <-f.done:
				delete(b.fetches, old)
			default:
			}
		}
		f = &fetching{done: make(chan struct{})}
		b.fetches[at] = f
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if at.edges {
				b.set.FetchEdges(ctx, name, at.off, at.count)
			} else {
				f.err = b.set.FetchAhead(ctx, name, at.off, at.count)
			}
			close(f.done)
		}()
	}
	select {
	case <-f.done:
		delete(b.fetches, at)
		if joined && f.err != nil {
			return bridge.ErrCold // the file may have moved since. Look again
		}
		return f.err
	case <-time.After(wait):
		return bridge.ErrCold
	}
}

// Drain journals every unstable byte at shutdown. Not a sync receipt.
func (b *WorksetBackend) Drain(ctx context.Context) error {
	if !b.ready.Load() {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.log.release()
	if b.flushAll(ctx) != 0 {
		return errors.New("unstable bytes were not journaled")
	}
	b.log.release()
	return b.set.Settle(b.set.Staged())
}

// read returns one range, fetching only its cold chunks first.
func (b *WorksetBackend) read(ctx context.Context, e drive.Entry, off uint64, count int) ([]byte, bool, uint32) {
	start := min(off, uint64(e.Size))
	end := min(start+uint64(count), uint64(e.Size))
	var extents []extent
	if u := b.unstable[e.Inode]; u != nil {
		for _, x := range u.extents {
			if uint64(x.off) <= start && uint64(x.end()) >= end {
				return bytes.Clone(x.data[start-uint64(x.off) : end-uint64(x.off)]), end == uint64(e.Size), 0
			}
		}
		extents = u.extents
	}
	data, _, err := b.set.ReadAt(e.Path, start, int(end-start))
	if errors.Is(err, bridge.ErrCold) {
		if err = b.fetch(span{e.Inode, int(start), int(end - start), false}, e.Path, refusalMs*time.Millisecond); err == nil {
			data, _, err = b.set.ReadAt(e.Path, start, int(end-start))
		}
	}
	if err != nil {
		return nil, false, worksetStatus(err)
	}
	if extents != nil {
		data = append(make([]byte, 0, end-start), data...)[:end-start] // zeros past the old end
		for _, x := range extents {
			if from, to := max(x.off, int(start)), min(x.end(), int(end)); from < to {
				copy(data[from-int(start):], x.data[from-x.off:to-x.off])
			}
		}
	}
	return data, end == uint64(e.Size), 0
}

// settle waits until every reply given so far is recoverable on this Mac.
func (b *WorksetBackend) settle() error {
	if !b.ready.Load() {
		return nil // nothing was accepted
	}
	return b.set.Settle(b.set.Staged())
}

// away is how long the server has not been reachable.
func (b *WorksetBackend) away() time.Duration {
	since := b.began
	if b.ready.Load() {
		if since = b.set.Status().Away; since.IsZero() {
			return 0
		}
	}
	return time.Since(since)
}

func (b *WorksetBackend) Do(ctx context.Context, r Request) (Result, uint32) {
	out, code := Result{}, uint32(jukebox)
	if b.ready.Load() {
		out, code = b.do(ctx, r)
		if code == 28 && b.settleHeld(ctx) {
			out, code = b.do(ctx, r)
		}
	}
	if code == jukebox && r.Proc == 6 && b.away() > patience {
		return Result{}, 5
	}
	if code != jukebox || !b.abandoned.Load() {
		return out, code
	}
	if bytes.Equal(r.Handle, b.Root()) && (r.Proc == 1 || r.Proc == 4 || r.Proc >= 18 && r.Proc <= 20) {
		// Unmounting looks at the root, whatever happened to the files.
		return Result{Handle: r.Handle, Capacity: drive.Status{Used: 1, Quota: 1}, Entry: drive.Entry{Path: "/", Inode: bridge.RootID, Kind: "dir", Mode: 0700, Links: 2}}, 0
	}
	return Result{}, 5
}

// settleHeld turns estimates into what the writes really cost. The drive is
// only full if it is still full after that.
func (b *WorksetBackend) settleHeld(ctx context.Context) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held == 0 {
		return false
	}
	b.flushAll(ctx)
	return true
}
func (b *WorksetBackend) do(ctx context.Context, r Request) (Result, uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, code := b.resolve(r.Handle)
	if code != 0 {
		return Result{}, code
	}
	out := Result{Entry: e, Handle: bytes.Clone(r.Handle)}
	name := e.Path
	if r.Proc == 3 || r.Proc >= 8 && r.Proc <= 14 {
		if e.Kind != "dir" {
			return Result{}, 20
		}
		if !component(r.Name) {
			return Result{}, 22
		}
		name = path.Join(e.Path, r.Name)
		out.Parent = e
	}
	// done reloads the affected entry and its parent after a change.
	done := func(p string) (Result, uint32) {
		child, err := b.set.Stat(p)
		if err != nil {
			return Result{}, worksetStatus(err)
		}
		out.Entry, out.Handle = b.overlay(child), b.handle(child.Inode)
		if out.Parent.Kind != "" {
			out.Parent, _ = b.set.Stat(out.Parent.Path)
		}
		return out, 0
	}
	switch r.Proc {
	case 1, 4, 5, 19, 20:
		return out, 0
	case 2:
		return b.setattr(ctx, r, e, done)
	case 3:
		return done(name)
	case 6:
		if e.Kind != "file" {
			return Result{}, 22
		}
		data, eof, code := b.read(ctx, e, r.Offset, int(r.Count))
		if code != 0 {
			return Result{}, code
		}
		out.Data, out.EOF = data, eof
		return out, 0
	case 7:
		return b.write(ctx, r, e, done)
	case 8:
		return b.create(ctx, r, name, done)
	case 9, 10:
		op := drive.Operation{Kind: "mkdir", Path: name, Mode: 0755}
		if r.Proc == 10 {
			op = drive.Operation{Kind: "symlink", Path: name, Target: r.Target}
		} else if r.Mode != nil {
			op.Mode = *r.Mode
		}
		if code := b.change(ctx, op); code != 0 {
			return Result{}, code
		}
		return done(name)
	case 12, 13:
		if code := b.change(ctx, drive.Operation{Kind: map[uint32]string{12: "unlink", 13: "rmdir"}[r.Proc], Path: name}); code != 0 {
			return Result{}, code
		}
		return done(e.Path)
	case 14:
		dest, code := b.resolve(r.Other)
		if code != 0 {
			return Result{}, code
		}
		if dest.Kind != "dir" {
			return Result{}, 20
		}
		if !component(r.NewName) {
			return Result{}, 22
		}
		to := path.Join(dest.Path, r.NewName)
		if to == name {
			return done(name)
		}
		if code := b.change(ctx, drive.Operation{Kind: "rename", Path: name, To: to}); code != 0 {
			return Result{}, code
		}
		return done(to)
	case 15:
		dir, code := b.resolve(r.Other)
		if code != 0 {
			return Result{}, code
		}
		if dir.Kind != "dir" {
			return Result{}, 20
		}
		if !component(r.Name) {
			return Result{}, 22
		}
		if e.Kind != "file" {
			return Result{}, notSupported
		}
		to := path.Join(dir.Path, r.Name)
		if code := b.change(ctx, drive.Operation{Kind: "link", Path: e.Path, To: to}); code != 0 {
			return Result{}, code
		}
		return done(to)
	case 16:
		if e.Kind != "dir" {
			return Result{}, 20
		}
		out.Entries, out.ByInode = b.set.List(e.Path), true
		return out, 0
	case 18:
		out.Capacity = b.set.Capacity()
		return out, 0
	case 21:
		if e.Kind != "file" {
			return Result{}, 22
		}
		if b.flush(ctx, e.Inode) != 0 && (!b.abandoned.Load() || b.writes == nil || b.writes.file.Sync() != nil) {
			// macOS tells the program that all is well after any other error.
			// Nobody waits after an abandon, so the write log makes it true.
			return Result{}, jukebox
		}
		out.Synced = true
		return out, 0
	}
	return Result{}, notSupported
}

func (b *WorksetBackend) setattr(ctx context.Context, r Request, e drive.Entry, done func(string) (Result, uint32)) (Result, uint32) {
	if r.Mode == nil && r.Size == nil && r.Mtime == nil {
		// Access times are not stored. Attributes report mtime instead.
		return done(e.Path)
	}
	if r.Size == nil && b.unstable[e.Inode] == nil && (r.Mode == nil || *r.Mode == e.Mode) && (r.Mtime == nil || *r.Mtime == e.ModifiedNs) {
		return done(e.Path) // macOS repeats itself after each create. Do not journal it
	}
	switch e.Kind {
	case "dir":
		if r.Size != nil {
			return Result{}, 21
		}
		mode := e.Mode
		if r.Mode != nil {
			mode = *r.Mode
		}
		if code := b.change(ctx, drive.Operation{Kind: "setattr", Path: e.Path, SetMode: &mode, SetMtime: r.Mtime}); code != 0 {
			return Result{}, code
		}
		return done(e.Path)
	case "file":
		edit := bridge.LocalEdit{Path: e.Path, Mode: r.Mode, Mtime: r.Mtime}
		if r.Size != nil {
			if *r.Size > bridge.MaxLocalFile {
				return Result{}, 27
			}
			size := int(*r.Size)
			edit.Truncate = &size
		}
		if code := b.flush(ctx, e.Inode); code != 0 {
			return Result{}, code
		}
		if code := b.save(ctx, edit); code != 0 {
			return Result{}, code
		}
		return done(e.Path)
	}
	return Result{}, notSupported
}

// As RFC 1813 section 4.4 recommends, the owner may write through a handle
// regardless of mode. The client checked permission at open. Git relies on it
// for loose objects made read-only before their first flush.
func (b *WorksetBackend) write(ctx context.Context, r Request, e drive.Entry, done func(string) (Result, uint32)) (Result, uint32) {
	if e.Kind != "file" || int(r.Count) != len(r.Data) {
		return Result{}, 22
	}
	if r.Offset > bridge.MaxLocalFile || uint64(len(r.Data)) > bridge.MaxLocalFile-r.Offset {
		return Result{}, 27
	}
	if code := b.trim(ctx); code != 0 {
		return Result{}, code
	}
	if len(r.Data) > 0 {
		u := b.unstable[e.Inode]
		if b.buffered.Load()+int64(len(r.Data)) > maxBuffered || u == nil && len(b.unstable) >= maxUnstable {
			if code := b.flushAll(ctx); code != 0 {
				return Result{}, code
			}
			u = nil
		}
		// A large file passes through instead of gathering here. If the journal
		// is full the bytes wait here, within the bound above, and nobody waits
		// for them. This happens before the new data is taken, so a refused
		// write leaves no trace.
		if u != nil && r.Stability != 0 {
			if code := b.flush(ctx, e.Inode); code != 0 {
				return Result{}, code
			}
			u = nil
		} else if u != nil && !b.full() && (u.size()+len(r.Data) >= bridge.MaxLocalSave || len(u.extents) > maxUnstable) {
			if code := b.flush(atOnce, e.Inode); code != 0 && code != jukebox {
				return Result{}, code
			}
			u = b.unstable[e.Inode]
		}
		now := time.Now().UnixNano()
		if u == nil {
			u = &unstableFile{}
		}
		if r.Stability == 0 && (!b.promise(u, e, false, extent{int(r.Offset), r.Data}) ||
			b.writes != nil && b.writes.write(e.Inode, int(r.Offset), now, r.Data) != nil) {
			// No room for it or to remember it, so it is saved now or refused.
			b.promise(u, e, true)
			if code := b.flush(ctx, e.Inode); code != 0 {
				return Result{}, code
			}
			r.Stability, u = 2, &unstableFile{}
		}
		b.unstable[e.Inode] = u
		b.buffered.Add(-int64(u.size()))
		u.add(int(r.Offset), r.Data)
		b.buffered.Add(int64(u.size()))
		u.mtime = now
	}
	if r.Stability != 0 {
		if code := b.flush(ctx, e.Inode); code != 0 {
			if u := b.unstable[e.Inode]; code != jukebox && u != nil {
				b.buffered.Add(-int64(u.size())) // only this write, see above
				b.hold(u, 0, 0, true)
				delete(b.unstable, e.Inode)
			}
			return Result{}, code
		}
	}
	out, code := done(e.Path)
	out.Synced = r.Stability != 0
	return out, code
}

func (b *WorksetBackend) create(ctx context.Context, r Request, name string, done func(string) (Result, uint32)) (Result, uint32) {
	if prior, err := b.set.Stat(name); err == nil {
		switch {
		case r.Unchecked && prior.Kind == "file":
			if r.Size == nil || *r.Size != 0 {
				return done(name)
			}
			zero := uint64(0)
			return b.setattr(ctx, Request{Size: &zero}, prior, done)
		case len(r.Exclusive) == 8 && bytes.Equal(prior.CreateVerifier, r.Exclusive):
			return done(name)
		}
		return Result{}, 17
	}
	edit := bridge.LocalEdit{Path: name, Create: true, Mode: r.Mode, Mtime: r.Mtime, Verifier: r.Exclusive}
	if edit.Mode == nil && len(r.Exclusive) == 0 {
		mode := uint32(0644)
		edit.Mode = &mode
	}
	if code := b.save(ctx, edit); code != 0 {
		return Result{}, code
	}
	return done(name)
}

// Set is nil before Attach.
func (b *WorksetBackend) Set() *bridge.WorkingSet {
	if !b.ready.Load() {
		return nil
	}
	return b.set
}
