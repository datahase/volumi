// Package nfs3 is a synthetic alternative adapter for synthetic workspaces.
// Network admission is separate from the storage and XDR implementation.
package nfs3

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

type Service struct {
	Stable   bool
	Backend  Backend
	UID, GID uint32
	Verifier [8]byte
	refused  refusals
}
type Backend interface {
	Do(context.Context, Request) (Result, uint32)
}
type Request struct {
	Unchecked             bool
	Atime, Mtime          *int64
	Exclusive             []byte
	Proc, Stability       uint32
	Handle, Other, Data   []byte
	Name, NewName, Target string
	Offset                uint64
	Count                 uint32
	Mode                  *uint32
	Size                  *uint64
}
type Result struct {
	Capacity      drive.Status
	Entry, Parent drive.Entry
	Handle, Data  []byte
	Entries       []drive.Entry
	EOF           bool
	Synced        bool
	ByInode       bool // directory cookies are identities, not positions
}

// Each opaque capability names one inode in one session. Paths are hints
// validated on every operation. Never follow a replaced pathname to a new inode.
type DriveBackend struct {
	local     *writeBehind
	view      heldView
	warmSmall bool
	// One entry per remembered directory or symlink. -1 means the mount may still
	// cache an alias with different ancestry. Only a new session clears it.
	linkDepth map[uint64]int
	mu        sync.Mutex // one change at a time
	client    remote
	// With lanes, names guards the maps below, history, recent, room and capacity.
	lanes      bool
	names      sync.Mutex
	history    history
	recent     recent
	asked      bool // do not base this change on recent
	outdated   bool // the server refused this change for its revision, or a guess
	capacity   drive.Status
	capacityAt time.Time
	scans      scans
	inspect    bool
	// No later mutation can pass a failed post-receipt barrier.
	fence uint64
	// A grant exists only after remember assigned a session handle, so this
	// map is bounded by the same limit as keys. NFSv3 cannot identify close
	// or prove the first write comes from the creating descriptor.
	initial    map[uint64]uint64
	handles    map[string]uint64
	keys       map[uint64]string
	paths      map[string]uint64
	aliases    map[uint64]map[string]struct{}
	detached   map[uint64]lostAlias
	maxHandles int
	commits    CommitCounters
	// The prior successful mutation's attributes, bound to this session and
	// an exact workspace revision. Never reuse a pathname across revisions.
	lastRevision uint64
	lastEntry    drive.Entry
	lastRead     readSpot
	awaySince    atomic.Int64
	room         roomCheck
}

const readAhead = 1 << 20 // the most the server sends at once

type readSpot struct{ id, offset uint64 }

func NewDriveBackend(ctx context.Context, c *bridge.Client) (*DriveBackend, []byte, error) {
	e, err := c.Stat(ctx, "/")
	if err != nil {
		return nil, nil, err
	}
	if e.Kind != "dir" || e.Inode < 2 {
		return nil, nil, os.ErrInvalid
	}
	// Fail before export when paired with a server predating atomic lookup.
	if _, err := c.Lookup(ctx, "/", e.Inode, ".volumi-lookup-check"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	b := &DriveBackend{maxHandles: maxSessionHandles, aliases: make(map[uint64]map[string]struct{}), detached: make(map[uint64]lostAlias), linkDepth: map[uint64]int{}, client: remote{Client: c}, initial: map[uint64]uint64{}, handles: map[string]uint64{}, keys: map[uint64]string{}, paths: map[string]uint64{}}
	b.inspect = c.UsesInspection() || c.Held()
	if c.Held() {
		rev, err := c.Revision(ctx)
		if err != nil {
			return nil, nil, err
		}
		b.preload(ctx, e, rev)
	}
	h, err := b.remember(e)
	return b, h, err
}

// Twice the names a drive can hold. The rest is for files that came and went.
const maxSessionHandles = 1 << 18

// CommitCounters contains only session counts, never names or capabilities.
type CommitCounters struct {
	CarriedAttributes, VerifiedSmallWrites, ReboundSmallWrites                                    uint64
	UnknownHandle, AfterRemove, AfterOverwrite, StaleStat, NoMapping, Rediscovered, BarrierFailed uint64
}

func (b *DriveBackend) CommitStats() CommitCounters {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.names.Lock()
	defer b.names.Unlock()
	return b.commits
}

type lostAlias struct {
	parent uint64
	reason uint32
}

func (b *DriveBackend) unbind(name string, reason uint32) {
	id := b.paths[name]
	if id == 0 {
		return
	}
	delete(b.paths, name)
	delete(b.aliases[id], name)
	delete(b.initial, id)
	if len(b.aliases[id]) == 0 {
		delete(b.aliases, id)
		b.detached[id] = lostAlias{parent: b.paths[path.Dir(name)], reason: reason}
	}
}

func (b *DriveBackend) bind(name string, id uint64) {
	if b.paths[name] == id {
		return
	}
	b.unbind(name, 14)
	if b.aliases[id] == nil {
		b.aliases[id] = make(map[string]struct{})
	}
	b.aliases[id][name] = struct{}{}
	b.paths[name] = id
	delete(b.detached, id)
}

// A handle can outlive its only *known* path. Try a single bounded
// authenticated listing in the last parent, never a recursive search.
// Neither a matching name nor an old listing is a COMMIT acknowledgement.
func (b *DriveBackend) recoverSibling(ctx context.Context, id, rev uint64) (drive.Entry, uint32) {
	lost := b.detached[id]
	for dir := range b.aliases[lost.parent] {
		list, err := b.client.List(ctx, dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			return drive.Entry{}, backendStatus(err)
		}
		for _, entry := range list {
			if entry.Inode != id || entry.Kind != "file" || path.Dir(entry.Path) != dir || !component(path.Base(entry.Path)) {
				continue
			}
			e, err := b.client.StatAtRevision(ctx, entry.Path, rev)
			if err != nil {
				return drive.Entry{}, backendStatus(err)
			}
			if e.Inode != id || e.Kind != "file" {
				break
			}
			if _, err = b.remember(e); err != nil {
				return drive.Entry{}, 5
			}
			b.commits.Rediscovered++
			return e, 0
		}
		break
	}
	switch lost.reason {
	case 12, 13:
		b.commits.AfterRemove++
	case 14:
		b.commits.AfterOverwrite++
	case 1:
		b.commits.StaleStat++
	default:
		b.commits.NoMapping++
	}
	return drive.Entry{}, 70
}

func (b *DriveBackend) remember(e drive.Entry) ([]byte, error) {
	if len(b.paths) >= b.maxHandles && b.paths[e.Path] == 0 {
		return nil, os.ErrInvalid
	}
	k, ok := b.keys[e.Inode]
	if !ok {
		if len(b.keys) >= b.maxHandles {
			// These files lost every known name. A client that still asks for
			// one gets a stale handle, and a lookup issues a new one.
			for id := range b.detached {
				delete(b.handles, b.keys[id])
				delete(b.keys, id)
			}
			clear(b.detached)
		}
		if len(b.keys) >= b.maxHandles {
			return nil, os.ErrInvalid
		}
		var token [32]byte
		if _, err := rand.Read(token[:]); err != nil {
			return nil, err
		}
		k = string(token[:])
		if b.handles[k] != 0 {
			return nil, os.ErrInvalid
		}
		b.handles[k] = e.Inode
		b.keys[e.Inode] = k
	}
	if prior := b.paths[e.Path]; prior != e.Inode {
		delete(b.initial, prior)
	}
	if e.Kind == "dir" || e.Kind == "symlink" {
		b.noteDepth(e.Inode, e.Path)
	}
	b.bind(e.Path, e.Inode)
	return []byte(k), nil
}
func (b *DriveBackend) resolve(ctx context.Context, h []byte) (drive.Entry, uint32) {
	id, ok := b.handles[string(h)]
	if !ok {
		return drive.Entry{}, 70
	}
	for p := range b.aliases[id] {
		if e, ok := b.view.fetch(p, id); ok {
			return e, 0
		}
		e, err := b.client.Stat(ctx, p)
		if err == nil && e.Inode == id {
			b.view.save(e)
			return e, 0
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return drive.Entry{}, backendStatus(err)
		}
		b.unbind(p, 1)
	}
	return drive.Entry{}, 70
}
func backendStatus(err error) uint32 {
	switch {
	case errors.Is(err, bridge.ErrPending), errors.Is(err, bridge.ErrJournal):
		return 5
	case errors.Is(err, syscall.ENOSPC):
		return 28
	case errors.Is(err, syscall.EFBIG):
		return 27
	case errors.Is(err, syscall.ENOTEMPTY):
		return 66
	case errors.Is(err, syscall.ENOTDIR):
		return 20
	case errors.Is(err, os.ErrNotExist):
		return 2
	case errors.Is(err, os.ErrPermission):
		return 13
	case errors.Is(err, bridge.ErrConflict):
		return 70
	case errors.Is(err, os.ErrInvalid):
		return 22
	}
	return 5
}

// uncertain has the kernel repeat a change that met a lost answer. Use it when
// the change was not sent, or for a WRITE or SETATTR, where a repeat is harmless.
func uncertain(err error) uint32 {
	if errors.Is(err, bridge.ErrPending) && !errors.Is(err, bridge.ErrJournal) {
		return jukebox
	}
	return backendStatus(err)
}

// unsent has the kernel repeat a change that failed before it was sent.
func unsent(change bool, err error) uint32 {
	if change && errors.Is(err, bridge.ErrUnreachable) {
		return jukebox
	}
	return backendStatus(err)
}

func component(s string) bool {
	return s != "" && s != "." && s != ".." && len(s) <= 255 && utf8.ValidString(s) && !strings.ContainsAny(s, "/\x00")
}
func safeLink(target string) bool { return drive.ConfinedLink("/link", target) }

func (b *DriveBackend) noteDepth(id uint64, name string) {
	depth := strings.Count(name, "/")
	if prev, ok := b.linkDepth[id]; ok && prev != depth {
		depth = -1
	}
	b.linkDepth[id] = depth
}

func (b *DriveBackend) safeTarget(name, target string) bool {
	if !strings.HasPrefix(target, "../") {
		return safeLink(target)
	}
	if !drive.ConfinedLink(name, target) {
		return false
	}
	// Require a chain of known directory handles at their original depth.
	// Missing ancestry or a move to a different depth fails closed.
	for p := path.Dir(name); p != "/"; p = path.Dir(p) {
		if b.linkDepth[b.paths[p]] != strings.Count(p, "/") {
			return false
		}
	}
	return true
}

// The cache and each returned result must have independent ownership, including
// the EXCLUSIVE verifier used to check first-write grants after SETATTR.
func cloneAttributes(e drive.Entry) drive.Entry {
	if e.AccessedNs != nil {
		atime := *e.AccessedNs
		e.AccessedNs = &atime
	}
	e.CreateVerifier = bytes.Clone(e.CreateVerifier)
	if e.Xattrs != nil {
		attrs := make(map[string][]byte, len(e.Xattrs))
		for key, value := range e.Xattrs {
			attrs[key] = bytes.Clone(value)
		}
		e.Xattrs = attrs
	}
	return e
}

// A single bounded post-op hint. Large xattrs always use authoritative Stat.
func (b *DriveBackend) cacheAttributes(e drive.Entry, revision uint64) {
	b.lastEntry, b.lastRevision = drive.Entry{}, 0
	if e.Kind != "file" || len(e.Xattrs) > 64 || len(e.CreateVerifier) > 8 {
		return
	}
	budget := 64 << 10
	for key, value := range e.Xattrs {
		budget -= len(key) + len(value)
		if budget < 0 {
			return
		}
	}
	b.lastEntry, b.lastRevision = cloneAttributes(e), revision
}

func (b *DriveBackend) cachedAttributes(r Request, rev uint64) (drive.Entry, bool) {
	// Only reuse a hint after checking this exact revision with the server.
	// For speculative COMMIT the barrier itself validates the revision.
	if (r.Proc != 2 && r.Proc != 7 && r.Proc != 21) || rev == 0 || rev != b.lastRevision {
		return drive.Entry{}, false
	}
	e := b.lastEntry
	if e.Inode != b.handles[string(r.Handle)] || b.paths[e.Path] != e.Inode {
		return drive.Entry{}, false
	}
	if _, bound := b.aliases[e.Inode][e.Path]; !bound {
		return drive.Entry{}, false
	}
	return cloneAttributes(e), true
}

func changing(proc uint32) bool { return proc == 2 || proc >= 7 && proc <= 15 }

// Do waits out a short outage. macOS would repeat a refused change only after
// 5, 10 and then 20 seconds, and gives a soft mount's request up after 30.
func (b *DriveBackend) Do(ctx context.Context, r Request) (Result, uint32) {
	if k, ok := ctx.Value(lookKey{}).(*look); ok {
		return b.look(ctx, r, k)
	}
	for end := time.Now().Add(outageWait); ; {
		out, code := b.do(ctx, r)
		if b.local != nil {
			return out, code
		}
		now := time.Now().UnixNano()
		if !b.client.Away() {
			b.awaySince.Store(0)
		} else if b.awaySince.CompareAndSwap(0, now); code == 5 && r.Proc != 21 && !changing(r.Proc) && now-b.awaySince.Load() < 3*int64(outageWait) {
			// A question is safe to repeat. Without a server for longer it fails
			// at once, or browsing would hang at every name.
			code = jukebox
		}
		if code != jukebox || !time.Now().Before(end) {
			return out, code
		}
		select {
		case <-ctx.Done():
			return out, code
		case <-time.After(outageWait / 20):
		}
	}
}

// finish learns the result of a change whose answer was lost, for as long as Do
// waits. A repeated delete or rename would report an error for its own success.
func (b *DriveBackend) finish(ctx context.Context, err error) error {
	for end := time.Now().Add(outageWait); errors.Is(err, bridge.ErrPending) && b.local == nil && ctx.Err() == nil && time.Now().Before(end); {
		back := b.client.away()
		time.Sleep(outageWait / 20)
		back()
		if next := b.client.Settle(ctx); next != nil {
			err = next
		} else if state, _ := b.client.VerifiedState(); state == "idle" {
			return nil
		}
	}
	return err
}

var outageWait = 5 * time.Second // plus at most two 8 second requests

func (b *DriveBackend) do(ctx context.Context, r Request) (out Result, code uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.names.Lock()
	defer b.names.Unlock()
	if b.lanes && changing(r.Proc) {
		id, other := b.handles[string(r.Handle)], b.handles[string(r.Other)]
		if r.Proc >= 12 {
			b.history.moves++
			defer func() { b.history.moves++ }()
		}
		defer func() { b.history.note(id, other, out.Entry.Inode) }()
		grant := b.initial[id]
		b.asked = false
		for try := 0; ; try++ {
			if out, code = b.serve(ctx, r); !b.outdated {
				break
			}
			// Definitely not applied. Look at the drive as it is now, and decide again.
			b.outdated, b.asked = false, true
			b.recent = recent{}
			if grant != 0 {
				b.initial[id] = grant
			}
			if try == 8 {
				code = jukebox
				break
			}
		}
	} else {
		out, code = b.serve(ctx, r)
	}
	if b.room.on && b.local == nil {
		if changing(r.Proc) {
			b.room.result(code, r.Proc, len(r.Data))
		} else if r.Proc == 18 && code == 0 {
			// Programs that look first must not be promised what is refused.
			if left, known := b.roomLeft(ctx); known {
				c := &out.Capacity
				c.Used = max(c.Used, c.Quota-max(0, left))
			}
		}
	}
	return out, code
}

func (b *DriveBackend) serve(ctx context.Context, r Request) (out Result, code uint32) {
	sent := time.Now()
	if result, status, handled := b.localCall(ctx, r); handled {
		return result, status
	}
	v := &b.view
	if v.active && !b.client.CheckHold(ctx, v.revision) {
		v.reset()
	}
	if ctx.Err() != nil {
		return out, 5
	}
	if len(r.Handle) != 32 || b.handles[string(r.Handle)] == 0 {
		if r.Proc == 21 {
			b.commits.UnknownHandle++
		}
		return out, 70
	}
	changes := changing(r.Proc)
	if changes || r.Proc == 21 {
		// One lost answer must not refuse every later change until a remount.
		if err := b.client.Settle(ctx); err != nil {
			return out, uncertain(err)
		}
	}
	if r.Proc == 3 {
		if !component(r.Name) {
			return out, 22
		}
		id := b.handles[string(r.Handle)]
		for dir := range b.aliases[id] {
			if v.active {
				if parent, ok := v.fetch(dir, id); ok {
					if child, found, known := v.child(parent, r.Name); known {
						if !found {
							return out, 2
						}
						h, err := b.remember(child)
						if err != nil {
							return out, 5
						}
						return Result{Entry: child, Parent: parent, Handle: h}, 0
					}
				}
				snap, err := b.client.Inspect(ctx, dir, id, r.Name)
				if err != nil {
					v.reset()
					if errors.Is(err, os.ErrNotExist) {
						return out, 5
					}
					return out, backendStatus(err)
				}
				if snap.Entry == nil || snap.Revision != v.revision {
					v.reset()
					return out, 70
				}
				if snap.Entry.Kind != "dir" {
					return out, 20
				}
				v.save(*snap.Entry)
				if snap.Child == nil {
					v.putNegative(v.epoch, v.revision, dir, id, r.Name)
					return out, 2
				}
				v.save(*snap.Child)
				h, err := b.remember(*snap.Child)
				if err != nil {
					return out, 5
				}
				return Result{Entry: *snap.Child, Parent: *snap.Entry, Handle: h}, 0
			}
			entry, err := b.client.Lookup(ctx, dir, id, r.Name)
			if err != nil {
				return out, backendStatus(err)
			}
			h, err := b.remember(*entry.Child)
			if err != nil {
				return out, 5
			}
			return Result{Entry: *entry.Child, Handle: h, Parent: entry.Parent}, 0
		}
		return out, 70
	}
	if b.inspect && r.Proc == 6 {
		id := b.handles[string(r.Handle)]
		// Neighbouring reads of a held drive fetch and share one aligned block.
		base := r.Offset &^ (readAhead - 1)
		within := r.Offset-base+uint64(r.Count) <= readAhead
		last := b.lastRead
		b.lastRead = readSpot{id, r.Offset}
		ahead := within && v.active && b.client.Held() && last.id == id && last.offset != r.Offset &&
			max(last.offset, r.Offset)-min(last.offset, r.Offset) <= readAhead
		part := func(block []byte) []byte {
			block = block[min(r.Offset-base, uint64(len(block))):]
			return block[:min(int(r.Count), len(block))]
		}
		for alias := range b.aliases[id] {
			if prior, ok := v.fetch(alias, id); ok {
				data, ok := b.client.HeldRange(prior, r.Offset, r.Count)
				if !ok && within && r.Offset < uint64(prior.Size) {
					if data, ok = b.client.HeldRange(prior, base, readAhead); ok {
						data = part(data)
					}
				}
				if ok {
					v.reads++
					return Result{Entry: prior, Handle: bytes.Clone(r.Handle), Data: data, EOF: r.Offset+uint64(len(data)) == uint64(prior.Size)}, 0
				}
			}
			var e *drive.Entry
			var data []byte
			var eof bool
			err := bridge.ErrUnreachable
			if ahead {
				if e, data, _, err = b.client.ReadCurrent(ctx, alias, id, base, readAhead); err == nil && e != nil {
					data = part(data)
					eof = r.Offset+uint64(len(data)) >= uint64(e.Size)
				}
			}
			if err != nil { // not tried, or too much for a slow connection
				e, data, eof, err = b.client.ReadCurrent(ctx, alias, id, r.Offset, r.Count)
			}
			if err != nil {
				return out, backendStatus(err)
			}
			if e == nil {
				b.unbind(alias, 1)
				continue
			}
			if e.Kind != "file" {
				return out, 22
			}
			v.save(*e)
			return Result{Entry: *e, Handle: bytes.Clone(r.Handle), Data: data, EOF: eof}, 0
		}
		return out, 70
	}
	var staleHint uint64
	if r.Proc == 21 {
		if b.client.PrepareCommit(ctx) != nil {
			return Result{}, 5
		}
		// A post-stat binds all attributes and permissions to one exact
		// revision. Ask the server to validate that revision and flush the
		// inode in one locked operation. Never speculate during recovery.
		if b.inspect && b.fence == 0 {
			if prior, ok := b.cachedAttributes(r, b.lastRevision); ok {
				delete(b.initial, prior.Inode)
				b.fence = b.lastRevision
				err := b.client.CommitFile(ctx, b.lastRevision, prior.Inode)
				switch err {
				case nil:
					b.fence = 0
					return Result{Entry: prior, Handle: bytes.Clone(r.Handle), Synced: true}, 0
				case bridge.ErrConflict:
					// Only a definite stale revision allows a fresh resolution.
					// No mutation is replayed. Reject an equal or older snapshot.
					staleHint = b.lastRevision
					b.lastEntry, b.lastRevision = drive.Entry{}, 0
					b.fence = 0
				default:
					b.commits.BarrierFailed++
					return Result{}, 5
				}
			}
		}
	}
	var err error
	var rev uint64
	var e drive.Entry
	var child *drive.Entry
	var resolved, guessed bool
	switch r.Proc {
	case 18:
		if b.inspect {
			id := b.handles[string(r.Handle)]
			for alias := range b.aliases[id] {
				if prior, ok := v.fetch(alias, id); ok && v.capacity.Quota > 0 && v.capacity.Revision == v.revision {
					out.Capacity, e, resolved = v.capacity, prior, true
					break
				}
				snapshot, err := b.client.InspectCapacity(ctx, alias, id)
				if err != nil {
					if errors.Is(err, os.ErrNotExist) {
						// Missing endpoint, not a negative handle lookup.
						return out, 5
					}
					return out, backendStatus(err)
				}
				if snapshot.Entry == nil {
					b.unbind(alias, 1)
					continue
				}
				if v.active && v.revision == snapshot.Revision {
					v.save(*snapshot.Entry)
					v.capacity = snapshot.Capacity
				}
				out.Capacity, e, resolved = snapshot.Capacity, *snapshot.Entry, true
				break
			}
			if !resolved {
				return out, 70
			}
		}
	case 1, 4, 5, 6, 19, 20:
		// These calls never consume a workspace revision.
	default:
		if rev, e, resolved = b.guess(r); resolved {
			if r.Proc >= 8 && !component(r.Name) {
				return out, 22
			}
			guessed = true
		} else if b.inspect {
			name := ""
			if r.Proc >= 8 && r.Proc <= 10 {
				if !component(r.Name) {
					return out, 22
				}
				name = r.Name
			}
			id := b.handles[string(r.Handle)]
			for alias := range b.aliases[id] {
				if prior, ok := v.fetch(alias, id); ok {
					if name == "" {
						rev, e, resolved = v.revision, prior, true
						break
					}
					if item, found, known := v.child(prior, name); known {
						rev, e, resolved = v.revision, prior, true
						if found {
							child = &item
						}
						break
					}
				}
				snapshot, err := b.client.Inspect(ctx, alias, id, name)
				if err != nil {
					// A missing endpoint is not a negative lookup.
					if errors.Is(err, os.ErrNotExist) {
						return out, 5
					}
					return out, unsent(changes, err)
				}
				if snapshot.Entry == nil {
					b.unbind(alias, 1)
					continue
				}
				rev, e, child, resolved = snapshot.Revision, *snapshot.Entry, snapshot.Child, true
				b.learn(rev, &e)
				break
			}
		}
		if !resolved {
			rev, err = b.client.Revision(ctx)
			if err != nil {
				return out, unsent(changes, err)
			}
			e, resolved = b.cachedAttributes(r, rev)
		}
	}
	if staleHint != 0 && rev <= staleHint {
		b.fence = staleHint
		return Result{}, 5
	}
	if !resolved {
		var status uint32
		e, status = b.resolve(ctx, r.Handle)
		if status == 70 && r.Proc == 21 && len(b.aliases[b.handles[string(r.Handle)]]) == 0 {
			e, status = b.recoverSibling(ctx, b.handles[string(r.Handle)], rev)
		}
		if status != 0 {
			return out, status
		}
	}
	out.Entry = e
	out.Handle = append([]byte(nil), r.Handle...)
	if r.Proc == 21 {
		if e.Kind != "file" {
			return Result{}, 22
		}
		// Retry an uncertain COMMIT with the stronger whole-workspace barrier.
		if b.fence != 0 && b.fence != rev {
			return Result{}, 5
		}
		delete(b.initial, e.Inode)
		retry := b.fence != 0
		b.fence = rev
		if retry {
			err = b.client.Stable(ctx, rev)
		} else {
			err = b.client.CommitFile(ctx, rev, e.Inode)
		}
		if err != nil {
			b.commits.BarrierFailed++
			return Result{}, 5
		}
		b.fence = 0
		out.Synced = true
		return out, 0
	}
	name := e.Path
	var op drive.Operation
	initializing := false
	if r.Mode != nil && *r.Mode > 0777 {
		return out, 22
	}
	if r.Proc >= 8 && r.Proc <= 14 {
		if e.Kind != "dir" {
			return out, 20
		}
		if !component(r.Name) {
			return out, 22
		}
		name = path.Join(e.Path, r.Name)
		out.Parent = e
	}
	switch r.Proc {
	case 1, 4, 19, 20:
		return out, 0
	case 2:
		op = drive.Operation{Kind: "setattr", Path: name, SetMode: r.Mode, AccessedNs: r.Atime, SetMtime: r.Mtime}
		if r.Size != nil && (*r.Size != uint64(e.Size) || r.Mode == nil) {
			if *r.Size > drive.MaxFile {
				return out, 27
			}
			if e.Kind != "file" {
				return out, 22
			}
			if e.Mode&0200 == 0 {
				return out, 13
			}
			op.Kind = "truncate"
			op.Size = int64(*r.Size)
		} else if r.Mode == nil && r.Atime == nil && r.Mtime == nil {
			return out, 10004
		}
	case 5:
		if e.Kind != "symlink" {
			return out, 22
		}
		if !b.safeTarget(e.Path, e.Target) || (strings.HasPrefix(e.Target, "../") && b.linkDepth[e.Inode] != strings.Count(e.Path, "/")) {
			return Result{}, 13
		}
		out.Data = []byte(e.Target)
		return out, 0
	case 6:
		if e.Kind != "file" {
			return out, 22
		}
		if e.Mode&0400 == 0 {
			return out, 13
		}
		if r.Count > 1<<20 {
			return out, 22
		}
		if r.Offset >= uint64(e.Size) {
			out.EOF = true
			return out, 0
		}
		n := min(uint64(r.Count), uint64(e.Size)-r.Offset)
		out.Data, err = b.client.Read(ctx, e, int64(r.Offset), int(n))
		if err != nil {
			return out, backendStatus(err)
		}
		out.EOF = r.Offset+n == uint64(e.Size)
		return out, 0
	case 7:
		if r.Stability > 2 || e.Kind != "file" || len(r.Data) > 1<<20 || int(r.Count) != len(r.Data) {
			return out, 22
		}
		if e.Mode&0200 == 0 {
			// The grant applies to one original RPC, never a combined payload.
			if ctx.Value(zeroBatchKey{}) != nil {
				return out, 13
			}
			// Darwin may flush the creating descriptor after its initial
			// SETATTR removed owner write (e.g. Git loose objects).
			if b.initial[e.Inode] != e.Version || e.Version == 0 || e.Size != 0 || r.Offset != 0 || r.Count == 0 || e.Links != 1 {
				return out, 13
			}
			initializing = true
			break
		}
		if r.Offset > drive.MaxFile || uint64(len(r.Data)) > drive.MaxFile-r.Offset {
			return out, 27
		}
		op = drive.Operation{Kind: "write", Path: name, Data: r.Data, Offset: int64(r.Offset)}
	case 8, 9, 10:
		if !b.inspect && !guessed {
			prior, err := b.client.Stat(ctx, name)
			if err == nil {
				child = &prior
			} else if !errors.Is(err, os.ErrNotExist) {
				return out, unsent(true, err)
			}
		}
		if child != nil {
			prior := *child
			if r.Proc == 8 && r.Unchecked {
				delete(b.initial, prior.Inode)
				if prior.Kind != "file" {
					return out, 17
				}
				if r.Size != nil && *r.Size == 0 {
					if prior.Mode&0200 == 0 {
						return out, 13
					}
					op = drive.Operation{Kind: "truncate", Path: name, Size: 0}
					break
				}
				// Inspection resolved the exact parent and existing child in
				// one locked snapshot. A no-op open needs no second status
				// request. Legacy stat and truncation paths remain fenced.
				if !b.inspect {
					if now, err := b.client.Revision(ctx); err != nil || now != rev {
						return Result{}, 70
					}
				}
				out.Entry = prior
				out.Handle, err = b.remember(prior)
				if err != nil {
					return Result{}, 5
				}
				return out, 0
			}
			if r.Proc == 8 && len(r.Exclusive) == 8 && bytes.Equal(prior.CreateVerifier, r.Exclusive) {
				out.Entry = prior
				out.Handle, err = b.remember(prior)
				if err != nil {
					return Result{}, 5
				}
				return out, 0
			}
			return out, 17
		}
		if r.Proc == 8 {
			if left, known := b.roomLeft(ctx); known && left <= 0 {
				return out, 28
			}
		}
		op = drive.Operation{Kind: map[uint32]string{8: "create", 9: "mkdir", 10: "symlink"}[r.Proc], Path: name}
		op.AccessedNs, op.SetMtime = r.Atime, r.Mtime
		if r.Proc == 8 && len(r.Exclusive) == 8 {
			op.Mode = 0600
			op.CreateVerifier = r.Exclusive
		}
		if r.Mode != nil {
			op.SetMode = r.Mode
			op.Mode = *r.Mode
		}
		if r.Proc == 10 {
			if !b.safeTarget(name, r.Target) {
				return out, 22
			}
			op.Target = r.Target
		}
	case 12, 13:
		op = drive.Operation{Kind: map[uint32]string{12: "unlink", 13: "rmdir"}[r.Proc], Path: name}
	case 14, 15:
		dest, code := b.resolve(ctx, r.Other)
		if code != 0 {
			return out, code
		}
		if dest.Kind != "dir" {
			return out, 20
		}
		leaf := r.NewName
		if r.Proc == 15 {
			leaf = r.Name
		}
		if !component(leaf) {
			return out, 22
		}
		op = drive.Operation{Kind: map[uint32]string{14: "rename", 15: "link"}[r.Proc], Path: name, To: path.Join(dest.Path, leaf)}
		if r.Proc == 14 {
			src, err := b.client.Stat(ctx, name)
			if err != nil {
				return out, unsent(true, err)
			}
			if b.client.Held() {
				snapshot, err := b.client.Inspect(ctx, dest.Path, dest.Inode, leaf)
				if err != nil {
					return out, unsent(true, err)
				}
				if snapshot.Entry == nil || snapshot.Revision != rev {
					return out, 70
				}
				if snapshot.Child != nil && snapshot.Child.Inode == src.Inode {
					return out, 0
				}
			} else if dst, err := b.client.Stat(ctx, op.To); err == nil && dst.Inode == src.Inode {
				return out, 0
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				return out, unsent(true, err)
			}
		}
	case 18:
		if b.inspect {
			return out, 0
		}
		out.Capacity, err = b.client.Capacity(ctx)
		if err != nil {
			return Result{}, 5
		}
		return out, 0
	case 16:
		if e.Kind != "dir" {
			return out, 20
		}
		if b.inspect {
			out.Entries, err = b.client.ListAtRevision(ctx, name, rev)
			if errors.Is(err, bridge.ErrConflict) {
				return Result{}, 10003
			}
			if err != nil {
				return Result{}, backendStatus(err)
			}
			out.ByInode = b.lanes
			return out, 0
		}
		out.Entries, err = b.client.List(ctx, name)
		if err != nil {
			return out, backendStatus(err)
		}
		if now, err := b.client.Revision(ctx); err != nil || now != rev {
			return out, 10003
		}
		out.ByInode = b.lanes
		return out, 0
	default:
		return out, 10004
	}
	if b.fence != 0 {
		return Result{}, 5
	}
	// Revoke before submission. A lost receipt can hide a committed
	// namespace change, so a failed attempt must not restore the grant.
	switch r.Proc {
	case 7, 15:
		delete(b.initial, e.Inode)
	case 12, 13:
		delete(b.initial, b.paths[name])
	case 14:
		delete(b.initial, b.paths[op.To])
		for p, id := range b.paths {
			if p == name || strings.HasPrefix(p, name+"/") {
				delete(b.initial, id)
			}
		}
	}
	priorIndex := v.snapshotIndex(rev)
	names := v.snapshotNames()
	v.reset()
	var post drive.Entry
	// A second barrier, which reads the whole drive again, is only for a server
	// that has not said it syncs before each receipt.
	stable := r.Proc == 7 && r.Stability != 0 && !b.client.ReceiptSynced()
	failed := func(err error) uint32 {
		if b.lanes && (errors.Is(err, bridge.ErrStale) || guessed && bridge.Rejected(err)) {
			b.outdated = true
			return jukebox
		}
		// Safe to repeat: the rest was finished by its ID, or is an error.
		if r.Proc == 2 || r.Proc == 7 || r.Proc == 8 && (r.Unchecked || len(r.Exclusive) == 8) {
			return uncertain(err)
		}
		return backendStatus(err)
	}
	if b.inspect && (r.Proc == 2 || r.Proc >= 7 && r.Proc <= 10) {
		if initializing {
			post, err = b.client.InitializeWithPost(ctx, rev, e, r.Data, stable)
		} else if r.Proc == 7 {
			post, err = b.client.ApplyWriteWithPost(ctx, rev, e, op, stable)
		} else {
			post, err = b.client.ApplyWithPost(ctx, rev, op, stable)
			err = b.finish(ctx, err)
		}
		if err != nil {
			return out, failed(err)
		}
		out.Synced = stable
		// Existing object operations must never rebind a capability.
		// A newly created name must return the requested kind and verifier.
		if r.Proc == 2 || r.Proc == 7 || op.Kind == "truncate" {
			prior := e
			if r.Proc == 8 {
				prior = *child
			}
			if post.Inode != prior.Inode || post.Kind != prior.Kind {
				post = drive.Entry{}
			}
		} else if post.Kind != map[uint32]string{8: "file", 9: "dir", 10: "symlink"}[r.Proc] || !bytes.Equal(post.CreateVerifier, r.Exclusive) {
			post = drive.Entry{}
		}
	} else if initializing {
		if err = b.client.InitializeCreatedFile(ctx, rev, e, r.Data, stable); err != nil {
			return out, failed(err)
		}
		out.Synced = stable
	} else if stable {
		// Failure may follow publication. Keep the exact mutation pending until
		// the receipt and its precise revision both pass verification.
		if err = b.client.ApplyStable(ctx, rev, op); err != nil {
			return out, failed(err)
		}
		out.Synced = true
	} else if err = b.finish(ctx, b.client.Apply(ctx, rev, op)); err != nil {
		return out, failed(err)
	}
	// macOS hides every failed COMMIT from the program, so do not ask for one
	// when the change is on the server's disk already.
	out.Synced = out.Synced || r.Proc == 7 && b.client.ReceiptSynced()
	if r.Stability != 0 && !out.Synced { // another server answered this time
		if b.client.Stable(ctx, rev+1) != nil {
			return out, 5
		}
		out.Synced = true
	}
	defer func() { b.advance(rev, r.Proc, e.Inode, out.Entry, sent) }()
	if r.Proc == 12 || r.Proc == 13 {
		b.unbind(name, r.Proc)
		b.capacityAt = time.Time{}
		out.Parent = drive.Entry{}
		return out, 0
	}
	if r.Proc == 14 {
		moved := map[string]uint64{}
		for p, id := range b.paths {
			if p == name || strings.HasPrefix(p, name+"/") {
				moved[op.To+p[len(name):]] = id
				b.unbind(p, 14)
			}
		}
		b.unbind(op.To, 14)
		for p, id := range moved {
			if _, tracked := b.linkDepth[id]; tracked {
				b.noteDepth(id, p)
			}
			b.bind(p, id)
		}
		name = op.To
	}
	if r.Proc == 15 {
		b.bind(op.To, e.Inode)
	}
	// Apply already verified the authoritative receipt. Optional post-op
	// attributes must not turn a known commit into a rejected mutation.
	if post.Inode >= 2 && post.Path == name && post.Version == rev+1 {
		out.Entry = post
	} else {
		out.Entry, err = b.client.StatAtRevision(ctx, name, rev+1)
		if err != nil {
			return Result{Synced: out.Synced}, 0
		}
	}
	out.Handle, err = b.remember(out.Entry)
	if err != nil {
		return Result{Synced: out.Synced}, 0
	}
	b.cacheAttributes(out.Entry, rev+1)
	if r.Proc != 2 && (r.Proc < 7 || r.Proc > 10) {
		names = heldNames{}
		priorIndex = heldIndex{}
	}
	b.afterPost(rev+1, out.Entry, names, priorIndex, r.Proc == 9)
	if b.inspect && r.Proc == 2 && op.Kind == "setattr" {
		b.client.RebindAcknowledgedContent(rev, e, out.Entry)
	}
	if b.warmSmall && v.active {
		if r.Proc == 7 && r.Offset == 0 && b.client.RememberHeldContent(out.Entry, r.Data) {
			b.commits.VerifiedSmallWrites++
		}
		if r.Proc == 2 && b.client.RebindHeldContent(e, out.Entry) {
			b.commits.ReboundSmallWrites++
		}
	}
	if r.Proc == 8 && op.Kind == "create" && (len(r.Exclusive) == 8 || out.Entry.Mode&0200 == 0) {
		b.initial[out.Entry.Inode] = out.Entry.Version
	} else if r.Proc == 2 {
		initial := b.initial[e.Inode]
		delete(b.initial, e.Inode)
		// Darwin may set timestamps after creating AppleDouble sidecars.
		firstMode := e.Mode == 0600 && r.Mode != nil && *r.Mode&0200 == 0 && len(e.CreateVerifier) == 8
		timesOnly := e.Mode&0200 == 0 && r.Mode == nil && r.Size == nil
		if initial != 0 && initial == e.Version && e.Size == 0 && e.Links == 1 && (firstMode || timesOnly) {
			b.initial[e.Inode] = out.Entry.Version
		}
	}
	out.Parent = drive.Entry{}
	return out, 0
}
