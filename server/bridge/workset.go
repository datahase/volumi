package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"volumi.local/server/drive"
	"volumi.local/server/writequeue"
)

const (
	maxLocalFile    = drive.MaxFile
	maxLocalHot     = 128 << 20
	maxLocalPending = 65536
	localRing       = 256 << 20
	rootID          = 1
	batchGap        = 50 * time.Millisecond
	peekFrames      = 256
	peekBytes       = 8 << 20
)

// Bounds of one file, and of the data in one Save.
const (
	MaxLocalFile = maxLocalFile
	MaxLocalSave = maxFrameData
	RootID       = rootID
)

// WorkingSet is an isolated single-writer namespace. A receipt means the
// change can be recovered on this Mac. Only Verified means the server holds
// it. It consumes a private Client and retains the durable hold on Close.
//
// Each local change is one journal frame and one generation. The publisher
// composes a prefix of the journal into one server transaction, so server
// revisions advance per batch and are tracked separately.
//
// fault is permanent: evidence disagreed or local storage failed, so nothing
// more is accepted or sent. offline only stops sending. The writer hold never
// expires, so local saves continue up to the journal bound until Reconnect.
type WorkingSet struct {
	root                string
	nodes               map[uint64]*localNode
	names               int
	idGen, idNext       uint64
	idImagined          uint64
	landed              *WorkingSet // what a batch that landed before this start must have done
	aliased             bool        // imagined tree only: an edited old file lost its last known name
	ids                 *identities
	remoteRev           uint64
	offline             error
	away                time.Time // when offline began
	capacity            drive.Status
	budget              budget
	mu                  sync.Mutex
	network             sync.RWMutex // shared by fetches, which all need the same server revision
	ahead               ahead
	c                   *Client
	q                   *writequeue.Queue
	local, verified     uint64
	durable             uint64 // generations covered by a completed local sync
	pending, limit      int
	maxNames            int // including the root and directories
	batches             uint64
	hot                 int
	fault               error
	closed              bool
	wake, changed, done chan struct{}
	flush, synced       chan struct{}
	cancel              context.CancelFunc
	reserve             func(*os.File) error
}

// localNode is one file, directory or symlink with a session identity. A file
// has one link per hard-linked name. The first link names it in the journal.
type localNode struct {
	id           uint64
	kind, target string // kind is empty for a regular file
	mode         uint32
	size         int
	mtime, ctime int64
	chunks       []chunk
	owed         []patch
	checked      uint64 // generation whose content was last compared with the server
	hash         string // content hash the server must report, set on confirmation or eviction
	verifier     []byte // exclusive create, so that a retry succeeds
	version      uint64 // generation of the last content or attribute change
	moved        uint64 // generation of the last change to its names
	links        []nameLink
	kids         map[string]uint64
	subdirs      int
	coming       bool // a window is fetching it
	early        bool // fetched before anyone asked
}
type nameLink struct {
	dir  uint64
	name string
}

// LocalEdit applies Truncate, then Data at Offset, then Mode and Mtime. Create
// takes only initial Data at offset zero.
type LocalEdit struct {
	Path     string
	Create   bool
	Mode     *uint32
	Truncate *int
	Mtime    *int64
	Offset   int
	Data     []byte
	Verifier []byte // with Create only
}
type MacReceipt struct {
	ID         string
	Generation uint64
}

// LocalStatus counts Local only once its frames are synced on this Mac.
type LocalStatus struct {
	Local, Verified   uint64
	Pending, HotBytes int
	JournalBytes      int64
	Batches           uint64
	Failure, Offline  error
	Away              time.Time // since when Offline, or zero
}

// State names where acknowledged data is, never a guess about the network.
func (s LocalStatus) State() string {
	switch {
	case s.Failure != nil:
		return "blocked"
	case errors.Is(s.Offline, syscall.ENOSPC):
		return "full" // the server answers, but has no room. Sending is retried
	case s.Offline != nil:
		return "offline"
	case s.Pending > 0:
		return "syncing"
	}
	return "synced"
}

func validLocalName(p string) bool {
	if len(p) < 2 || len(p) > 1024 || !utf8.ValidString(p) || !path.IsAbs(p) || path.Clean(p) != p || strings.ContainsRune(p, 0) {
		return false
	}
	for _, part := range strings.Split(p[1:], "/") {
		if len(part) > 255 {
			return false
		}
	}
	return true
}
func under(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

// Stricter than the server: it must never refuse a change already saved here.
func validMode(kind string, mode uint32) bool {
	need := uint32(0400) // readback needs owner read
	if kind == "dir" {
		need = 0700
	}
	return mode <= 0777 && mode&need == need
}

// OpenWorkingSet binds to a dedicated private directory and an initially
// empty workspace. No existing user namespace is imported. Reopening needs
// the same authenticated holder and only the marked batch may have landed.
func OpenWorkingSet(ctx context.Context, endpoint, workspace, token, root string) (*WorkingSet, error) {
	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") {
		return nil, os.ErrInvalid
	}
	c, err := New(endpoint, workspace, token)
	if err != nil {
		return nil, err
	}
	return OpenClientSet(ctx, c, root, false)
}

// OpenClientSet is OpenWorkingSet for a prepared client. moved states that the
// owner confirmed the same server now answers at this endpoint or certificate.
func OpenClientSet(ctx context.Context, c *Client, root string, moved bool) (*WorkingSet, error) {
	if err := c.OpenDurable(ctx, root); err != nil {
		return nil, err
	}
	ready := false
	var q *writequeue.Queue
	defer func() {
		if !ready {
			if q != nil {
				q.Close()
			}
			c.Close()
		}
	}()
	if state, err := c.VerifiedState(); err != nil || state != "idle" {
		return nil, ErrJournal
	}
	if err := c.bindOrigin(root, moved); err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "pending-writes")
	if err := c.CheckQueueLocation(root, dir); err != nil {
		return nil, err
	}
	// Separate queue identity prevents either helper consuming the other's frames.
	binding := "local-" + hex.EncodeToString(c.ticketMAC(holdTicket{}, 99))
	q, err := writequeue.Open(dir, binding, localRing)
	if err != nil {
		return nil, err
	}
	frames, tip, err := q.Pending(maxLocalPending)
	if err != nil {
		return nil, err
	}
	if tip == 0 {
		if r, e := c.Revision(ctx); e != nil || r != 0 {
			return nil, errors.Join(ErrConflict, e)
		}
	}
	if tip != 0 {
		if err = c.RequireActiveTicket(root); err != nil {
			return nil, err
		}
	}
	if err = c.UseStableMutations(ctx); err != nil {
		return nil, err
	}
	c.patient = true // a full batch can outlast the interactive deadline
	rev, err := c.AcquireDurableHold(ctx, root)
	if err != nil {
		return nil, err
	}
	remote, batch := q.Remote()
	if err = c.checkLead(ctx, rev, remote, batch); err != nil {
		return nil, err
	}
	room, err := c.roomLeft(ctx)
	if err != nil {
		return nil, err
	}
	base := tip - uint64(len(frames))
	w := newSet()
	w.root, w.c, w.q, w.remoteRev, w.capacity = root, c, q, rev, room.Status
	w.local, w.verified = base, base
	if w.maxNames, err = c.nameLimit(ctx); err != nil {
		return nil, err
	}
	landed := 0
	if rev != remote {
		landed = batch.Count
	}
	if w.ids, err = openIdentities(filepath.Join(root, "file-ids"), tip == 0); err != nil {
		return nil, err
	}
	defer func() {
		if !ready {
			w.ids.close()
		}
	}()
	// The listing already contains what a landed batch created.
	born := births(frames[:landed])
	if err := w.load(ctx, rev, func(e drive.Entry) uint64 {
		if id, ok := born[e.Path]; ok {
			return id
		}
		return w.ids.lookup(e.Inode)
	}); err != nil {
		return nil, err
	}
	if landed > 0 {
		// Without this replay the listing would only be compared with itself.
		// An unusual namespace history can defeat it, which must not block.
		w.landed = newSet()
		for _, m := range frames[:landed] {
			if w.landed.replay(c.hold, m, true) != nil {
				w.landed = nil
				break
			}
		}
	}
	for i, m := range frames {
		if m.ExpectedRevision != w.local {
			return nil, ErrConflict
		}
		if i < landed {
			// The listing already holds the whole batch. Only its stable
			// receipt and readback are still owed.
			w.local++
			w.budget.charge(0)
			w.pending++
			continue
		}
		cost := w.cost(m)
		if err := w.replay(c.hold, m, false); err != nil {
			return nil, err
		}
		w.budget.charge(cost)
		w.pending++
	}
	w.budget.left = 0
	w.budget.count(room)
	if w.local != tip || w.names > w.maxNames {
		return nil, ErrConflict
	}
	w.durable = w.local
	run, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	ready = true
	go w.syncer(run)
	go w.publish(run)
	w.signal()
	return w, nil
}

// ReleaseSet returns a drive to ordinary writers. It refuses while anything
// waits to sync, and cannot run beside a helper, which holds the same lock. A
// lost reply can be retried. Afterwards this journal never owns the drive again.
func ReleaseSet(ctx context.Context, c *Client, root string, moved bool) error {
	if err := c.OpenDurable(ctx, root); err != nil {
		return err
	}
	defer c.Close()
	if err := c.bindOrigin(root, moved); err != nil {
		return err
	}
	dir := filepath.Join(root, "pending-writes")
	if err := c.CheckQueueLocation(root, dir); err != nil {
		return err
	}
	t, err := c.loadTicket(root)
	if err != nil {
		return err
	}
	if t.phase == holdReleased {
		return nil
	}
	q, err := writequeue.Open(dir, "local-"+hex.EncodeToString(c.ticketMAC(holdTicket{}, 99)), localRing)
	if err != nil {
		return err
	}
	defer q.Close()
	frames, _, err := q.Pending(maxLocalPending)
	if err != nil {
		return err
	}
	remote, batch := q.Remote()
	if len(frames) != 0 || batch != nil {
		return ErrPending
	}
	if t.phase != holdReleasing {
		if err = c.RequireActiveTicket(root); err != nil {
			return err
		}
		rev, err := c.AcquireDurableHold(ctx, root)
		if err != nil {
			return err
		}
		if err = c.checkLead(ctx, rev, remote, nil); err != nil {
			return err
		}
	}
	return c.ReleaseDurableHold(ctx, root)
}

func newSet() *WorkingSet {
	now := time.Now().UnixNano()
	return &WorkingSet{names: 1, maxNames: maxNames, limit: maxLocalPending, reserve: metadataReserve,
		nodes: map[uint64]*localNode{rootID: {id: rootID, kind: "dir", mode: 0700, mtime: now, ctime: now, kids: map[string]uint64{}}},
		wake:  make(chan struct{}, 1), changed: make(chan struct{}), done: make(chan struct{}, 2),
		flush: make(chan struct{}, 1), synced: make(chan struct{})}
}

// load builds the namespace from the server's listings, one level at a time.
func (w *WorkingSet) load(ctx context.Context, rev uint64, ids func(drive.Entry) uint64) error {
	inodes := map[uint64]*localNode{}
	shared := map[*localNode]int{}
	for dirs := map[string][]string{"/": nil}; len(dirs) > 0; {
		lists, err := w.c.listAll(ctx, dirs, rev)
		if err != nil {
			return err
		}
		next := map[string][]string{}
		for dir := range dirs {
			for _, e := range lists[dir] {
				n := &localNode{id: ids(e), mode: e.Mode, version: w.local, mtime: e.ModifiedNs, ctime: max(e.ChangedNs, e.ModifiedNs)}
				ok := validLocalName(e.Path)
				switch e.Kind {
				case "file":
					ok = ok && validMode("", e.Mode) && e.Size <= maxLocalFile
					n.setCold(int(e.Size), w.local)
					n.hash, n.checked, n.verifier = e.Hash, w.local, e.CreateVerifier
					if e.Links > 1 {
						if first := inodes[e.Inode]; first != nil {
							n = first
						}
						inodes[e.Inode] = n
						shared[n] = e.Links
					}
				case "dir":
					ok = ok && validMode("dir", e.Mode)
					n.kind, n.kids = "dir", map[string]uint64{}
					next[e.Path] = nil
				case "symlink":
					ok = ok && drive.ConfinedLink(e.Path, e.Target)
					n.kind, n.target = "symlink", e.Target
				default:
					ok = false
				}
				if !ok {
					return ErrConflict
				}
				w.attach(n, w.find(dir), path.Base(e.Path))
			}
		}
		if w.names > w.maxNames {
			return writequeue.ErrFull
		}
		dirs = next
	}
	for n, want := range shared {
		if len(n.links) != want {
			return ErrConflict
		}
	}
	return nil
}

// listAll reads listings of one exact revision, a few at a time. A directory
// without names is listed completely.
func (c *Client) listAll(ctx context.Context, dirs map[string][]string, rev uint64) (map[string][]drive.Entry, error) {
	out := make(map[string][]drive.Entry, len(dirs))
	var mu sync.Mutex
	var group sync.WaitGroup
	var failed error
	slots := make(chan struct{}, 6)
	for dir, names := range dirs {
		slots <- struct{}{}
		mu.Lock()
		stop := failed != nil
		mu.Unlock()
		if stop {
			<-slots
			break
		}
		group.Add(1)
		go func() {
			defer group.Done()
			list, err := c.listSome(ctx, dir, rev, names, nil)
			mu.Lock()
			// Keep the first cause. It decides between offline and blocked.
			if err != nil && failed == nil {
				failed = err
			}
			out[dir] = list
			mu.Unlock()
			<-slots
		}()
	}
	group.Wait()
	return out, failed
}

// checkLead accepts a server ahead of the released base only by the precise
// marked batch. Never overlay another writer's publication or a rollback.
func (c *Client) checkLead(ctx context.Context, rev, base uint64, batch *writequeue.Batch) error {
	if rev == base {
		return nil
	}
	if batch == nil || rev != base+1 {
		return ErrConflict
	}
	var receipt drive.Receipt
	err := c.request(ctx, "GET", "mutations/"+batch.ID, nil, &receipt)
	if errors.Is(err, ErrUnreachable) {
		return err
	}
	if err != nil || receipt != (drive.Receipt{Revision: rev, Digest: batch.Digest, ID: batch.ID}) {
		return ErrConflict
	}
	return nil
}

// replay applies one saved frame. loose recreates what the server would have
// supplied, for offline inspection only.
func (w *WorkingSet) replay(holder string, m drive.Mutation, loose bool) error {
	op, edits, err := parseFrame(holder, m)
	if err != nil {
		return err
	}
	gen := m.ExpectedRevision + 1
	if op != nil {
		if loose {
			w.imagine(*op)
		}
		if err := w.checkName(*op); err != nil {
			return errors.Join(ErrConflict, err)
		}
		w.applyName(*op, gen)
	}
	for _, e := range edits {
		if loose {
			kind := "write"
			if e.create {
				kind = "create"
			}
			w.imagine(drive.Operation{Kind: kind, Path: e.path})
		}
		n := w.find(e.path)
		if e.create != (n == nil) || n != nil && n.kind != "" || e.create && w.parent(e.path) != nil {
			return ErrConflict
		}
		w.applyEdit(e, gen)
	}
	w.local = gen
	if w.hot > maxLocalHot {
		return writequeue.ErrFull
	}
	return nil
}

// find walks from the root. Paths are validated before they are stored.
func (w *WorkingSet) find(p string) *localNode {
	n := w.nodes[rootID]
	for rest := p[1:]; rest != ""; {
		var name string
		name, rest, _ = strings.Cut(rest, "/")
		if n = w.nodes[n.kids[name]]; n == nil {
			return nil
		}
	}
	return n
}
func (w *WorkingSet) path(n *localNode) string {
	if n.id == rootID {
		return "/"
	}
	l := n.links[0]
	return path.Join(w.path(w.nodes[l.dir]), l.name)
}
func (w *WorkingSet) attach(n, dir *localNode, name string) {
	w.nodes[n.id] = n
	n.links = append(n.links, nameLink{dir.id, name})
	dir.kids[name] = n.id
	if n.kind == "dir" {
		dir.subdirs++
	}
	w.names++
}
func (w *WorkingSet) detach(n, dir *localNode, name string) {
	n.links = slices.DeleteFunc(n.links, func(l nameLink) bool { return l == nameLink{dir.id, name} })
	delete(dir.kids, name)
	if n.kind == "dir" {
		dir.subdirs--
	}
	w.names--
}

// old reports a node that the imagined tree met rather than created.
func (n *localNode) old() bool { return n.id&(byInode<<1) != 0 }

// forget releases a node that lost its last name.
func (w *WorkingSet) forget(n *localNode) {
	if len(n.links) == 0 {
		w.aliased = w.aliased || n.old() && n.version > 0
		w.release(n)
		delete(w.nodes, n.id)
	}
}
func (w *WorkingSet) touch(dir *localNode, gen uint64) {
	now := time.Now().UnixNano()
	dir.version, dir.mtime, dir.ctime = gen, now, now
}

// pinned is the generation the server must reach before it can answer for
// this node at its current paths. Every link counts: any of them may be
// compared with a listing.
func (w *WorkingSet) pinned(n *localNode) uint64 {
	gen := max(n.version, n.moved)
	for _, l := range n.links {
		for d := w.nodes[l.dir]; ; d = w.nodes[d.links[0].dir] {
			gen = max(gen, d.moved)
			if len(d.links) == 0 { // the root
				break
			}
		}
	}
	return gen
}
func (w *WorkingSet) parent(p string) error {
	d := w.find(path.Dir(p))
	if d == nil {
		return os.ErrNotExist
	}
	if d.kind != "dir" {
		return syscall.ENOTDIR
	}
	return nil
}

// applyEdit applies one validated edit.
func (w *WorkingSet) applyEdit(e fileEdit, gen uint64) {
	now := time.Now().UnixNano()
	n := w.find(e.path)
	if e.create {
		n = &localNode{id: w.newID(gen), verifier: e.verifier}
		dir := w.find(path.Dir(e.path))
		w.attach(n, dir, path.Base(e.path))
		w.touch(dir, gen)
	}
	if e.truncate != nil {
		w.resize(n, *e.truncate, gen)
	}
	if len(e.data) > 0 {
		if n.size < 0 {
			w.resize(n, e.size, gen)
		}
		w.splice(n, e.offset, e.data, gen)
	}
	if e.create || e.truncate != nil || len(e.data) > 0 {
		n.hash = ""
	}
	n.mode, n.mtime, n.ctime, n.version = e.mode, e.mtime, now, gen
}

// checkName refuses every change the server would refuse. A frame rejected
// after its local receipt would block the journal behind it.
func (w *WorkingSet) checkName(op drive.Operation) error {
	if !validLocalName(op.Path) {
		return os.ErrInvalid
	}
	n := w.find(op.Path)
	switch op.Kind {
	case "mkdir", "symlink":
		if err := w.parent(op.Path); err != nil {
			return err
		}
		if n != nil {
			return os.ErrExist
		}
		if op.Kind == "mkdir" && !validMode("dir", op.Mode) {
			return syscall.EACCES
		}
		if op.Kind == "symlink" && !drive.ConfinedLink(op.Path, op.Target) {
			return os.ErrInvalid
		}
		if w.names >= w.maxNames {
			return syscall.ENOSPC
		}
		return nil
	}
	if n == nil {
		return os.ErrNotExist
	}
	switch op.Kind {
	case "setattr":
		if n.kind != "dir" || op.SetMode == nil {
			return os.ErrInvalid
		}
		if !validMode("dir", *op.SetMode) {
			return syscall.EACCES
		}
	case "unlink":
		if n.kind == "dir" {
			return syscall.EISDIR
		}
	case "rmdir":
		if n.kind != "dir" {
			return syscall.ENOTDIR
		}
		if len(n.kids) > 0 {
			return syscall.ENOTEMPTY
		}
	case "link", "rename":
		if !validLocalName(op.To) || under(op.To, op.Path) && op.Kind == "rename" {
			return os.ErrInvalid
		}
		if err := w.parent(op.To); err != nil {
			return err
		}
		dest := w.find(op.To)
		if op.Kind == "link" {
			switch {
			case dest != nil:
				return os.ErrExist
			case n.kind != "":
				return os.ErrInvalid
			case w.names >= w.maxNames:
				return syscall.ENOSPC
			}
			return nil
		}
		if dest != nil {
			switch {
			case n.kind == "dir" && dest.kind != "dir":
				return syscall.ENOTDIR
			case n.kind != "dir" && dest.kind == "dir":
				return syscall.EISDIR
			case dest.kind == "dir" && len(dest.kids) > 0:
				return syscall.ENOTEMPTY
			}
		}
		return w.checkMoved(n, op.To)
	default:
		return os.ErrInvalid
	}
	return nil
}

// checkMoved revalidates names and relative link targets below a new path.
func (w *WorkingSet) checkMoved(n *localNode, p string) error {
	if !validLocalName(p) || n.kind == "symlink" && !drive.ConfinedLink(p, n.target) {
		return os.ErrInvalid
	}
	for name, id := range n.kids {
		if err := w.checkMoved(w.nodes[id], p+"/"+name); err != nil {
			return err
		}
	}
	return nil
}
func (w *WorkingSet) applyName(op drive.Operation, gen uint64) {
	now := time.Now().UnixNano()
	n, dir, name := w.find(op.Path), w.find(path.Dir(op.Path)), path.Base(op.Path)
	switch op.Kind {
	case "mkdir":
		w.attach(&localNode{id: w.newID(gen), kind: "dir", mode: op.Mode, version: gen, mtime: now, ctime: now, kids: map[string]uint64{}}, dir, name)
	case "symlink":
		w.attach(&localNode{id: w.newID(gen), kind: "symlink", target: op.Target, mode: 0777, version: gen, mtime: now, ctime: now}, dir, name)
	case "setattr":
		n.mode, n.version, n.ctime = *op.SetMode, gen, now
		if op.SetMtime != nil {
			n.mtime = *op.SetMtime
		}
		return
	case "unlink", "rmdir":
		w.detach(n, dir, name)
		n.moved, n.ctime = gen, now
		w.forget(n)
	case "link", "rename":
		to := w.find(path.Dir(op.To))
		if op.Kind == "rename" {
			if dest := w.find(op.To); dest != nil {
				w.detach(dest, to, path.Base(op.To))
				dest.moved, dest.ctime = gen, now
				w.forget(dest)
			}
			w.detach(n, dir, name)
		}
		w.attach(n, to, path.Base(op.To))
		n.moved, n.ctime = gen, now
		w.touch(to, gen)
		if op.Kind == "link" {
			return
		}
	}
	w.touch(dir, gen)
}
func (w *WorkingSet) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}
func (w *WorkingSet) notify() { close(w.changed); w.changed = make(chan struct{}) }
func (w *WorkingSet) fail(err error) {
	if w.fault == nil {
		w.fault = err
	}
	close(w.synced)
	w.synced = make(chan struct{})
	w.notify()
}

// Local returns only resident bytes. Cold data needs an explicit Fetch.
// This avoids queuing a local lookup behind network I/O.
func (w *WorkingSet) Local(p string) ([]byte, uint32, uint64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil, 0, 0, os.ErrClosed
	}
	n := w.lookup(p)
	if n == nil {
		return nil, 0, 0, os.ErrNotExist
	}
	if !n.resident() {
		return nil, n.mode, n.version, ErrCold
	}
	return bytes.Clone(n.content(0, n.size)), n.mode, n.version, nil
}

// ReadAt is Local for one range. The result must not be modified.
func (w *WorkingSet) ReadAt(p string, off uint64, count int) (data []byte, eof bool, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := w.lookup(p)
	switch {
	case w.closed:
		return nil, false, os.ErrClosed
	case n == nil:
		return nil, false, os.ErrNotExist
	case n.kind != "":
		return nil, false, os.ErrInvalid
	}
	start := min(off, uint64(n.size))
	end := min(start+uint64(count), uint64(n.size))
	if !n.covers(int(start), int(end)) {
		return nil, false, ErrCold
	}
	if n.early {
		n.early = false
		w.ahead.used++
	}
	return n.content(int(start), int(end)), end == uint64(n.size), nil
}

var ErrCold = errors.New("file requires materialization")

func (w *WorkingSet) lookup(p string) *localNode {
	if p != "/" && !validLocalName(p) {
		return nil
	}
	return w.find(p)
}

func (w *WorkingSet) admit() error {
	switch {
	case w.closed:
		return os.ErrClosed
	case w.fault != nil:
		return w.fault
	case w.pending >= w.limit:
		return writequeue.ErrFull
	}
	return w.reserve(w.c.journal.directory)
}
func (w *WorkingSet) stage(m *drive.Mutation) error {
	m.ID = sealFrame(w.c.hold, *m)
	err := w.q.Stage(*m)
	if err != nil && !errors.Is(err, writequeue.ErrFull) {
		w.fail(err)
	}
	return err
}
func (w *WorkingSet) staged(cost int64) {
	w.budget.charge(cost)
	w.local++
	w.pending++
	select {
	case w.flush <- struct{}{}:
	default:
	}
}

// Save returns a Mac-only receipt after the whole transaction and cursor
// sync. No server response is needed here. One update per path per call.
func (w *WorkingSet) Save(edits ...LocalEdit) (MacReceipt, error) {
	r, err := w.StageSave(edits...)
	if err == nil {
		err = w.Settle(r.Generation)
	}
	return r, err
}

// Change saves one mkdir, rmdir, unlink, symlink, link, rename or directory
// setattr with the same Mac-only guarantee as Save.
func (w *WorkingSet) Change(op drive.Operation) (MacReceipt, error) {
	r, err := w.StageChange(op)
	if err == nil {
		err = w.Settle(r.Generation)
	}
	return r, err
}

// Settle returns nil once every change up to generation is recoverable on this
// Mac. Concurrent callers share one sync.
func (w *WorkingSet) Settle(generation uint64) error {
	for {
		w.mu.Lock()
		if generation <= w.durable || w.fault != nil {
			defer w.mu.Unlock()
			if generation <= w.durable {
				return nil
			}
			return w.fault
		}
		if generation > w.local {
			w.mu.Unlock()
			return os.ErrInvalid
		}
		synced := w.synced
		w.mu.Unlock()
		<-synced
	}
}

// Gate makes every local sync wait for its caller, see writequeue.Queue.Gate.
func (w *WorkingSet) Gate(gate func() (func(), error)) { w.q.Gate(gate) }

// Staged is the newest accepted generation. It may not be durable yet.
func (w *WorkingSet) Staged() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.local
}

// syncer is the group commit. Changes that arrive during one sync share the
// next. It drains on close, so no accepted change waits forever.
func (w *WorkingSet) syncer(ctx context.Context) {
	defer func() { w.done <- struct{}{} }()
	for {
		stop := false
		select {
		case <-ctx.Done():
			stop = true
		case <-w.flush:
		}
		w.mu.Lock()
		generation, broken := w.local, w.fault != nil
		w.mu.Unlock()
		if !broken {
			err := w.q.Commit()
			w.mu.Lock()
			if err != nil {
				w.fail(err)
			} else {
				w.reached(generation)
			}
			w.mu.Unlock()
		}
		if stop {
			return
		}
		w.signal()
	}
}
func (w *WorkingSet) reached(generation uint64) {
	if generation > w.durable {
		w.durable = generation
		close(w.synced)
		w.synced = make(chan struct{})
	}
}

// StageSave accepts edits that are not yet durable. Only Settle of the
// returned generation permits an acknowledgement.
func (w *WorkingSet) StageSave(edits ...LocalEdit) (MacReceipt, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var zero MacReceipt
	if len(edits) == 0 || len(edits) > maxFrameEdits {
		return zero, os.ErrInvalid
	}
	if err := w.admit(); err != nil {
		return zero, err
	}
	now := time.Now().UnixNano()
	m := drive.Mutation{ExpectedRevision: w.local}
	var plan []fileEdit
	var keep []*localNode
	longer := int64(0)
	added, delta, total := 0, 0, 0
	for _, e := range edits {
		total += len(e.Data)
		if !validLocalName(e.Path) || e.Offset < 0 || e.Offset > maxLocalFile || len(e.Data) > maxLocalFile-e.Offset || total > maxFrameData ||
			e.Truncate != nil && (*e.Truncate < 0 || *e.Truncate > maxLocalFile) || e.Create && (e.Truncate != nil || e.Offset != 0) || len(e.Verifier) != 0 && (!e.Create || len(e.Verifier) != 8) {
			return zero, os.ErrInvalid
		}
		n := w.find(e.Path)
		if e.Create && n != nil {
			return zero, os.ErrExist
		}
		if !e.Create && n == nil {
			return zero, os.ErrNotExist
		}
		for _, prior := range plan {
			if prior.path == e.Path || n != nil && slices.Contains(keep, n) {
				return zero, os.ErrInvalid
			}
		}
		f := fileEdit{path: e.Path, create: e.Create, truncate: e.Truncate, data: bytes.Clone(e.Data), offset: e.Offset, verifier: bytes.Clone(e.Verifier), mode: 0600, mtime: now}
		if e.Create {
			if err := w.parent(e.Path); err != nil {
				return zero, err
			}
			added++
			f.size = len(e.Data)
			delta += new(localNode).cost(nil, f.size, 0, f.size)
		} else {
			if n.kind != "" {
				return zero, os.ErrInvalid
			}
			f.path = w.path(n) // one name per hard-linked file orders its edits
			f.mode, f.mtime, f.size = n.mode, n.mtime, n.size
			if e.Truncate != nil || len(e.Data) > 0 {
				if e.Truncate != nil {
					longer += int64(max(0, *e.Truncate-n.size))
					f.size = *e.Truncate
				}
				if len(e.Data) > 0 {
					f.size = max(f.size, e.Offset+len(e.Data))
				}
				f.unlock = n.mode&0200 == 0
				f.mtime = now
				delta += n.cost(e.Truncate, f.size, e.Offset, len(e.Data))
			}
			if len(e.Data) == 0 {
				f.offset = 0
			}
			keep = append(keep, n)
		}
		if e.Mode != nil {
			f.mode = *e.Mode
		}
		if !validMode("", f.mode) {
			return zero, syscall.EACCES
		}
		if e.Mtime != nil {
			f.mtime = *e.Mtime
		}
		plan = append(plan, f)
		m.Ops = append(m.Ops, f.ops()...)
	}
	work := int64(0)
	for _, op := range m.Ops {
		if op.Kind == "write" || op.Kind == "truncate" {
			work += op.Size
		}
	}
	if work > maxFrameWork { // the server would refuse it after the receipt
		return zero, os.ErrInvalid
	}
	if w.names+added > w.maxNames {
		return zero, syscall.ENOSPC
	}
	if !w.room(delta, keep...) {
		return zero, writequeue.ErrFull
	}
	cost, err := w.afford(m, longer)
	if err != nil {
		return zero, err
	}
	if err := w.stage(&m); err != nil {
		return zero, err
	}
	for _, f := range plan {
		w.applyEdit(f, w.local+1)
	}
	w.staged(cost)
	return MacReceipt{m.ID, w.local}, nil
}

// StageChange is Change without the wait for durability.
func (w *WorkingSet) StageChange(op drive.Operation) (MacReceipt, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.admit(); err != nil {
		return MacReceipt{}, err
	}
	if err := w.checkName(op); err != nil {
		return MacReceipt{}, err
	}
	if op.Kind == "rename" && w.find(op.Path) == w.find(op.To) {
		return MacReceipt{"", w.local}, nil // POSIX: two names of one file
	}
	if op.Kind == "setattr" {
		op.Key = "dir" // journal grammar only, never sent
	}
	m := drive.Mutation{ExpectedRevision: w.local, Ops: []drive.Operation{op}}
	cost, err := w.afford(m, 0)
	if err != nil {
		return MacReceipt{}, err
	}
	if err := w.stage(&m); err != nil {
		return MacReceipt{}, err
	}
	w.applyName(op, w.local+1)
	w.staged(cost)
	return MacReceipt{m.ID, w.local}, nil
}

func (w *WorkingSet) entry(n *localNode, p string) drive.Entry {
	e := drive.Entry{Path: p, Inode: n.id, Kind: "file", Mode: n.mode, Size: int64(n.size), Version: max(n.version, n.moved), Links: len(n.links), ModifiedNs: n.mtime, ChangedNs: n.ctime, Target: n.target, CreateVerifier: n.verifier}
	if n.kind != "" {
		e.Kind = n.kind
	}
	if n.kind == "dir" {
		e.Links = 2 + n.subdirs
	}
	return e
}

// Node resolves an identity that survives renames for the life of this set.
func (w *WorkingSet) Node(id uint64) (drive.Entry, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := w.nodes[id]
	if n == nil {
		return drive.Entry{}, os.ErrNotExist
	}
	return w.entry(n, w.path(n)), nil
}
func (w *WorkingSet) Stat(p string) (drive.Entry, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := w.lookup(p)
	if n == nil {
		return drive.Entry{}, os.ErrNotExist
	}
	return w.entry(n, p), nil
}
func (w *WorkingSet) List(dir string) []drive.Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := []drive.Entry{}
	if n := w.lookup(dir); n != nil {
		for name, id := range n.kids {
			out = append(out, w.entry(w.nodes[id], path.Join(dir, name)))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// Capacity is the server quota. Free is what this Mac may still save, so the
// server's reserve and everything waiting in the journal count as used.
func (w *WorkingSet) Capacity() drive.Status {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.capacity
	if w.budget.known {
		c.Used = c.Quota - max(0, w.budget.left-w.budget.held-drive.SpareRoom(c.Quota))
	}
	return c
}

// Progress is closed at the next publication, failure or reconnection.
func (w *WorkingSet) Progress() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.changed
}

// sever is called with w.mu held. Trying again in vain does not restart the clock.
func (w *WorkingSet) sever(err error) {
	if w.offline == nil {
		w.away = time.Now()
	}
	w.offline = err
}

func (w *WorkingSet) Status() LocalStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	return LocalStatus{w.durable, w.verified, w.pending, w.hot, w.q.Bytes(), w.batches, w.fault, w.offline, w.away}
}
func (w *WorkingSet) WaitVerified(ctx context.Context, generation uint64) error {
	for {
		w.mu.Lock()
		if generation > w.local {
			w.mu.Unlock()
			return os.ErrInvalid
		}
		if generation <= w.verified {
			w.mu.Unlock()
			return nil
		}
		if w.closed {
			w.mu.Unlock()
			return os.ErrClosed
		}
		if err := errors.Join(w.fault, w.offline); err != nil {
			w.mu.Unlock()
			return err
		}
		changed := w.changed
		w.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// publish sends one batch at a time. Changes that arrive during a round trip
// form the next batch, so batches grow with latency and with load.
func (w *WorkingSet) publish(ctx context.Context) {
	defer func() { w.done <- struct{}{} }()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		}
		for start := time.Now(); w.publishOne(ctx); start = time.Now() {
			// Each batch costs a flush here and a transaction there. Let small
			// ones gather instead of competing with the foreground.
			w.mu.Lock()
			wait := time.Until(start.Add(batchGap))
			if w.pending >= maxBatchOps {
				wait = 0
			}
			w.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}
}
func (w *WorkingSet) publishOne(ctx context.Context) bool {
	// The network lock comes first. Reconnect may change this state.
	w.network.Lock()
	defer w.network.Unlock()
	w.mu.Lock()
	stopped := w.closed || w.fault != nil || w.offline != nil
	idle := w.pending == 0
	waiting := w.budget.tight && !w.budget.exact
	base := w.verified
	w.mu.Unlock()
	if stopped {
		return false
	}
	if idle {
		if waiting {
			w.recount(ctx)
		}
		return false
	}
	m, born, count, err := w.nextBatch(base)
	if err == nil {
		err = w.c.sendVerifiedMutation(ctx, m)
	}
	if err == nil {
		err = w.confirm(ctx, m, born, base+uint64(count))
	}
	w.mu.Lock()
	broken := w.fault
	w.mu.Unlock()
	if err == nil && broken == nil {
		err = w.q.AckBatch(m.ID)
	}
	w.mu.Lock()
	due := false
	defer func() {
		w.mu.Unlock()
		if due {
			w.recount(ctx)
		}
	}()
	switch {
	case broken != nil:
	case err == nil:
		w.budget.sent(count)
		due = w.budget.tight || time.Since(w.budget.counted) > recountAfter
		w.pending -= count
		w.verified += uint64(count)
		w.remoteRev = m.ExpectedRevision + 1
		w.batches++
		w.notify()
		return true
	case retryLater(err):
		w.sever(err)
		w.notify()
	default:
		w.fail(err)
	}
	return false
}

// nextBatch returns the marked batch again, byte for byte, or composes and
// durably marks a new one. Marking syncs its frames on this Mac first.
func (w *WorkingSet) nextBatch(base uint64) (drive.Mutation, map[string]uint64, int, error) {
	remote, mark := w.q.Remote()
	limit, bytes := peekFrames, int64(peekBytes)
	if mark != nil {
		limit, bytes = mark.Count, localRing
	}
	frames, err := w.q.Peek(limit, bytes)
	if mark == nil && err == nil {
		// Only a batch of nothing but deletes may use the server's reserve.
		same := func(m drive.Mutation) bool {
			empties := func(m drive.Mutation) bool { return m.Ops[0].Kind == "unlink" || m.Ops[0].Kind == "rmdir" }
			return empties(m) == empties(frames[0])
		}
		if w.short() {
			for i, m := range frames {
				if !same(m) {
					frames = frames[:i]
					break
				}
			}
		}
	}
	if err != nil || len(frames) == 0 || frames[0].ExpectedRevision != base {
		return drive.Mutation{}, nil, 0, errors.Join(ErrJournal, err)
	}
	m, count, err := compose(w.c.hold, remote, frames)
	if err != nil {
		return m, nil, 0, err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return m, nil, 0, err
	}
	sum := sha256.Sum256(raw)
	batch := writequeue.Batch{Count: count, ID: m.ID, Digest: hex.EncodeToString(sum[:])}
	if mark != nil {
		if *mark != batch {
			return m, nil, 0, ErrJournal
		}
		return m, births(frames[:count]), count, nil
	}
	if err = w.q.Mark(batch); err == nil {
		w.mu.Lock()
		w.reached(base + uint64(count))
		w.mu.Unlock()
	}
	return m, births(frames[:count]), count, err
}

// confirm reads back every name the batch touched, from listings of the exact
// new revision. An error response would latch the client's hold
// fault, so absence is proved by a listing, not a 404. A file changed again
// here since is checked by the batch that carries that change.
func (w *WorkingSet) confirm(ctx context.Context, m drive.Mutation, born map[string]uint64, generation uint64) error {
	want := expectation(m.Ops)
	if slices.ContainsFunc(m.Ops, func(op drive.Operation) bool { return op.Kind == "rename" || op.Kind == "unlink" }) {
		// A file that moved before its bytes were compared has a name here
		// that no batch mentions.
		w.mu.Lock()
		for _, n := range w.nodes {
			if n.kind == "" && n.version > n.checked && w.pinned(n) <= generation {
				want[w.path(n)] = true
			}
		}
		w.mu.Unlock()
	}
	touched := map[string][]string{}
	for p := range want {
		touched[path.Dir(p)] = append(touched[path.Dir(p)], path.Base(p))
	}
	lists, err := w.c.listAll(ctx, touched, m.ExpectedRevision+1)
	if err != nil {
		return err
	}
	found := map[string]drive.Entry{}
	for _, list := range lists {
		for _, e := range list {
			if _, ok := want[e.Path]; ok {
				found[e.Path] = e
			}
		}
	}
	var checks []evidence
	w.mu.Lock()
	for p, present := range want {
		e, ok := found[p]
		if ok != present {
			w.mu.Unlock()
			return ErrUpstream
		}
		if s := w.landed; s != nil && present {
			// An older file can have hard links the journal never mentions. An
			// edit through one of them would make this node stale.
			if n := s.find(p); n != nil && n.mode != 0 && (n.kind != "" || !n.old() || e.Links == 1 && !s.aliased) {
				if n.kind == "" && (e.Kind != "file" || e.ModifiedNs != n.mtime || n.size >= 0 && e.Size != int64(n.size)) ||
					n.kind != "" && e.Kind != n.kind || e.Mode != n.mode || e.Target != n.target {
					w.mu.Unlock()
					return ErrUpstream
				}
				if n.kind == "" && n.size >= 0 {
					checks = append(checks, n.evidence(e))
				}
			}
		}
		n := w.find(p)
		if !present || n == nil || w.pinned(n) > generation {
			continue
		}
		mine := w.entry(n, p)
		if e.Kind != mine.Kind || e.Mode != mine.Mode || e.Target != mine.Target || e.Kind == "file" &&
			(e.Size != mine.Size || e.ModifiedNs != mine.ModifiedNs || e.Links != mine.Links || n.hash != "" && n.hash != e.Hash) {
			w.mu.Unlock()
			return ErrUpstream
		}
		if e.Kind == "file" {
			checks = append(checks, n.evidence(e))
		}
	}
	w.mu.Unlock()
	for _, v := range checks {
		if err := w.c.compare(ctx, v); err != nil {
			return err
		}
	}
	var ids []identity
	for p, id := range born {
		e, ok := found[p]
		if !ok {
			return ErrUpstream
		}
		ids = append(ids, identity{e.Inode, id})
	}
	if err := w.ids.add(ids); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.landed = nil
	for _, v := range checks {
		if v.n.version <= generation {
			v.n.hash, v.n.checked, v.n.owed = v.e.Hash, generation, nil
		}
	}
	return nil
}

// Nothing was contradicted or lost here: no answer arrived, or the server has no space.
// Every retained frame keeps its identity, so sending it again is safe.
func retryLater(err error) bool {
	return !errors.Is(err, writequeue.ErrUncertain) && (errors.Is(err, ErrUnreachable) || errors.Is(err, syscall.ENOSPC))
}

// Reconnect resumes sending after offline. It proves this writer still owns
// the workspace and accounts for the exact server revision first. Lost
// ownership, a rollback or a foreign write blocks the set with its journal.
func (w *WorkingSet) Reconnect(ctx context.Context) error {
	w.network.Lock()
	defer w.network.Unlock()
	w.mu.Lock()
	if w.closed || w.fault != nil || w.offline == nil {
		defer w.mu.Unlock()
		if w.closed {
			return os.ErrClosed
		}
		return w.fault
	}
	w.mu.Unlock()
	remote, batch := w.q.Remote()
	rev, err := w.c.resumeHold(ctx, w.root)
	if err == nil {
		err = w.c.checkLead(ctx, rev, remote, batch)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if retryLater(err) {
		w.sever(err)
		return err
	}
	w.offline, w.away = nil, time.Time{}
	if err != nil {
		w.fail(err)
	} else {
		w.remoteRev = rev
		w.budget.tight, w.budget.exact = true, false
		w.notify()
	}
	w.signal()
	return err
}

// Close stops the workers and retains ownership and any outstanding journal.
// Its result describes resource closure only. It is not a sync receipt.
func (w *WorkingSet) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return os.ErrClosed
	}
	w.closed = true
	w.notify()
	w.cancel()
	w.mu.Unlock()
	<-w.done
	<-w.done
	w.network.Lock()
	defer w.network.Unlock()
	return errors.Join(w.q.Close(), w.ids.close(), w.c.Close())
}

func (w *WorkingSet) resident(p string, off, count int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := w.lookup(p)
	if n == nil || w.closed || w.entry(n, "").Kind != "file" {
		return false
	}
	for i := off / chunkSize; i < len(n.chunks) && i*chunkSize < off+count; i++ {
		if n.chunks[i].data == nil {
			return false
		}
	}
	return true
}

// Fetch materializes a whole file, and FetchRange the chunks of one range,
// under the exact remote generation. A concurrent Save never waits for it.
func (w *WorkingSet) Fetch(ctx context.Context, p string) error {
	return w.FetchRange(ctx, p, 0, maxLocalFile)
}

// FetchEdges makes the chunks around a coming write resident if it can. A
// write does not need them, but reading them back right after it does.
func (w *WorkingSet) FetchEdges(ctx context.Context, p string, off, count int) {
	e, err := w.Stat(p)
	if err != nil || w.Status().Offline != nil {
		return
	}
	if off%chunkSize != 0 && int64(off/chunkSize*chunkSize) < e.Size {
		w.FetchRange(ctx, p, off, 1)
	}
	if end := off + count; end%chunkSize != 0 && int64(end) < e.Size {
		w.FetchRange(ctx, p, end, 1)
	}
}
func (w *WorkingSet) FetchRange(ctx context.Context, p string, off, count int) error {
	if w.resident(p, off, count) {
		return nil // without waiting for an upload
	}
	w.network.RLock()
	defer w.network.RUnlock()
	return w.fetchRange(ctx, p, off, count)
}
func (w *WorkingSet) fetchRange(ctx context.Context, p string, off, count int) error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return os.ErrClosed
	}
	n := w.lookup(p)
	if n == nil {
		w.mu.Unlock()
		return os.ErrNotExist
	}
	at, want := w.path(n), w.entry(n, "")
	version, hash, revision := n.version, n.hash, w.remoteRev
	blocked, wait := errors.Join(w.fault, w.offline), w.pinned(n) > w.verified
	var cold []int
	total := 0
	for i := off / chunkSize; i < len(n.chunks) && i*chunkSize < off+count; i++ {
		if n.chunks[i].data == nil {
			cold = append(cold, i)
			total += n.chunkLen(i)
		}
	}
	w.mu.Unlock()
	switch {
	case want.Kind != "file":
		return os.ErrInvalid
	case len(cold) == 0:
		return nil
	case blocked != nil:
		return blocked
	case wait:
		// Changed or renamed here but not there yet. Retry after sync.
		return ErrCold
	case total > maxLocalHot:
		return os.ErrInvalid
	}
	parts, err := w.c.fetchChunks(ctx, at, want, hash, revision, cold)
	if err != nil {
		return w.lost(err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.accept(n, version, cold, parts)
}

// lost records a failed fetch. Any failed request latches the client's hold
// fault, so nothing more can be sent before a reconnect.
func (w *WorkingSet) lost(err error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lostLocked(err)
}
func (w *WorkingSet) lostLocked(err error) error {
	if retryLater(err) {
		w.sever(err)
		w.notify()
	} else {
		w.fail(err)
	}
	return err
}

// accept keeps fetched chunks if the file is still the one that was asked for.
func (w *WorkingSet) accept(n *localNode, version uint64, cold []int, parts [][]byte) error {
	if w.closed {
		return os.ErrClosed
	}
	if w.nodes[n.id] != n || n.version != version {
		return ErrCold
	}
	total := 0
	for _, part := range parts {
		total += len(part)
	}
	if !w.room(total, n) {
		return writequeue.ErrFull
	}
	for k, i := range cold {
		c := &n.chunks[i]
		for _, p := range n.owed {
			if at := p.off - i*chunkSize; at >= 0 && at < chunkSize && hashOf(parts[k][at:at+p.size]) != p.sum {
				w.fail(ErrUpstream)
				return ErrUpstream
			}
		}
		if c.sum != "" && c.sum != hashOf(parts[k]) {
			w.fail(ErrUpstream)
			return ErrUpstream
		}
		w.put(c, parts[k], c.gen)
	}
	return nil
}

// fetchChunks bypasses the bridge clean cache. It accepts only the file the
// server confirmed when it was saved, or listed when the set was opened. A file
// of one chunk is checked against that digest, a part of a larger file only
// against the server's digest of the range.
func (c *Client) fetchChunks(ctx context.Context, p string, want drive.Entry, hash string, revision uint64, cold []int) ([][]byte, error) {
	e, err := c.StatAtRevision(ctx, p, revision)
	if err != nil {
		return nil, err
	}
	return c.fetchListed(ctx, e, want, hash, cold)
}
func unchanged(e, want drive.Entry, hash string) bool {
	return e.Kind == "file" && e.Mode == want.Mode && e.Size == want.Size && e.ModifiedNs == want.ModifiedNs && (hash == "" || e.Hash == hash)
}
func (c *Client) fetchListed(ctx context.Context, e, want drive.Entry, hash string, cold []int) (_ [][]byte, err error) {
	if !unchanged(e, want, hash) {
		return nil, ErrUpstream
	}
	parts := make([][]byte, len(cold))
	for k, i := range cold {
		off := i * chunkSize
		if parts[k], err = c.readRemote(ctx, e, int64(off), min(chunkSize, int(e.Size)-off)); err != nil {
			return nil, err
		}
	}
	if len(cold) == chunkCount(int(e.Size)) && hashOf(parts...) != e.Hash {
		return nil, ErrUpstream
	}
	return parts, nil
}

// imagine adds placeholders for what the server would have supplied. A file
// it invents has size -1 and stays cold until a frame replaces it whole.
func (w *WorkingSet) imagine(op drive.Operation) {
	ensure := func(p, kind string) {
		dir := w.nodes[rootID]
		parts := strings.Split(p[1:], "/")
		for i, name := range parts {
			n := w.nodes[dir.kids[name]]
			if n == nil {
				n = &localNode{id: w.newID(imagined), kind: "dir", kids: map[string]uint64{}}
				if i == len(parts)-1 && kind != "dir" {
					n = &localNode{id: w.newID(imagined), size: -1}
				}
				w.attach(n, dir, name)
			} else if n.kind == "" && n.size < 0 && (i < len(parts)-1 || kind == "dir") {
				n.kind, n.size, n.kids = "dir", 0, map[string]uint64{} // renamed before its kind was known
			}
			dir = n
		}
	}
	if !validLocalName(op.Path) {
		return
	}
	for _, p := range []string{op.Path, op.To} {
		if p != "" && validLocalName(p) && path.Dir(p) != "/" {
			ensure(path.Dir(p), "dir")
		}
	}
	if op.Kind == "rename" && validLocalName(op.To) {
		if from, to := w.find(op.Path), w.find(op.To); to != nil && to.kind == "dir" {
			ensure(op.Path, "dir")
		} else if from != nil && from.kind == "dir" && to != nil {
			ensure(op.To, "dir")
		}
	}
	switch op.Kind {
	case "create", "mkdir", "symlink":
	case "rmdir", "setattr":
		ensure(op.Path, "dir")
	default:
		ensure(op.Path, "")
	}
}

// inspectPending recovers complete dirty files without issuing a network
// request or granting write authority. A file whose journal holds only a part
// is omitted, because the rest exists only on the server. An uncertain batch
// may already be committed. The caller supplies the writer's own identity.
func inspectPending(ctx context.Context, c *Client, root string) (out map[string]*localNode, err error) {
	if _, err = os.Lstat(filepath.Join(root, holdFile)); err != nil {
		return nil, err
	}
	if err = c.OpenDurable(ctx, root); err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, c.Close())
		if err != nil {
			out = nil
		}
	}()
	if err = c.bindOrigin(root, true); err != nil {
		return nil, err
	}
	t, err := c.loadTicket(root)
	if err != nil || t.phase != holdActive {
		return nil, ErrJournal
	}
	if state, e := c.VerifiedState(); e != nil || state != "idle" {
		return nil, ErrJournal
	}
	dir := filepath.Join(root, "pending-writes")
	if err = c.CheckQueueLocation(root, dir); err != nil {
		return nil, err
	}
	q, err := writequeue.Open(dir, "local-"+hex.EncodeToString(c.ticketMAC(holdTicket{}, 99)), localRing)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, q.Close()) }()
	frames, _, err := q.Pending(maxLocalPending)
	if err != nil {
		return nil, err
	}
	holder := hex.EncodeToString(c.ticketMAC(t, 0))
	w := newSet()
	for _, m := range frames {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if err = w.replay(holder, m, true); err != nil {
			return nil, err
		}
	}
	out = map[string]*localNode{}
	for _, n := range w.nodes {
		if n.kind == "" && n.version > 0 && n.resident() {
			out[w.path(n)] = n
		}
	}
	return out, nil
}
