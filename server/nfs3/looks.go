package nfs3

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// remote is the client as the change lane uses it. The lane holds the lock over
// names and handles, and gives it up while it waits for the network. Only looks
// use the lock then. They add names, but none while names move, see beginLook.
type remote struct {
	*bridge.Client
	names *sync.Mutex // nil without lanes
}

func (c remote) away() func() {
	if c.names == nil {
		return func() {}
	}
	c.names.Unlock()
	return c.names.Lock
}

func (c remote) Stat(ctx context.Context, name string) (drive.Entry, error) {
	defer c.away()()
	return c.Client.Stat(ctx, name)
}
func (c remote) StatAtRevision(ctx context.Context, name string, rev uint64) (drive.Entry, error) {
	defer c.away()()
	return c.Client.StatAtRevision(ctx, name, rev)
}
func (c remote) List(ctx context.Context, name string) ([]drive.Entry, error) {
	defer c.away()()
	return c.Client.List(ctx, name)
}
func (c remote) ListAtRevision(ctx context.Context, name string, rev uint64) ([]drive.Entry, error) {
	defer c.away()()
	return c.Client.ListAtRevision(ctx, name, rev)
}
func (c remote) Lookup(ctx context.Context, dir string, id uint64, name string) (drive.Lookup, error) {
	defer c.away()()
	return c.Client.Lookup(ctx, dir, id, name)
}
func (c remote) Inspect(ctx context.Context, p string, id uint64, name string) (bridge.Inspection, error) {
	defer c.away()()
	return c.Client.Inspect(ctx, p, id, name)
}
func (c remote) InspectCapacity(ctx context.Context, p string, id uint64) (bridge.Inspection, error) {
	defer c.away()()
	return c.Client.InspectCapacity(ctx, p, id)
}
func (c remote) Revision(ctx context.Context) (uint64, error) {
	defer c.away()()
	return c.Client.Revision(ctx)
}
func (c remote) Capacity(ctx context.Context) (drive.Status, error) {
	defer c.away()()
	return c.Client.Capacity(ctx)
}
func (c remote) Room(ctx context.Context) (int64, bool, error) {
	defer c.away()()
	return c.Client.Room(ctx)
}
func (c remote) Read(ctx context.Context, e drive.Entry, off int64, n int) ([]byte, error) {
	defer c.away()()
	return c.Client.Read(ctx, e, off, n)
}
func (c remote) ReadCurrent(ctx context.Context, name string, id, off uint64, n uint32) (*drive.Entry, []byte, bool, error) {
	defer c.away()()
	return c.Client.ReadCurrent(ctx, name, id, off, n)
}
func (c remote) Settle(ctx context.Context) error {
	defer c.away()()
	return c.Client.Settle(ctx)
}
func (c remote) PrepareCommit(ctx context.Context) error {
	defer c.away()()
	return c.Client.PrepareCommit(ctx)
}
func (c remote) CommitFile(ctx context.Context, rev, id uint64) error {
	defer c.away()()
	return c.Client.CommitFile(ctx, rev, id)
}
func (c remote) Stable(ctx context.Context, rev uint64) error {
	defer c.away()()
	return c.Client.Stable(ctx, rev)
}
func (c remote) Apply(ctx context.Context, rev uint64, op drive.Operation) error {
	defer c.away()()
	return c.Client.Apply(ctx, rev, op)
}
func (c remote) ApplyStable(ctx context.Context, rev uint64, op drive.Operation) error {
	defer c.away()()
	return c.Client.ApplyStable(ctx, rev, op)
}
func (c remote) ApplyWithPost(ctx context.Context, rev uint64, op drive.Operation, stable bool) (drive.Entry, error) {
	defer c.away()()
	return c.Client.ApplyWithPost(ctx, rev, op, stable)
}
func (c remote) ApplyWriteWithPost(ctx context.Context, rev uint64, e drive.Entry, op drive.Operation, stable bool) (drive.Entry, error) {
	defer c.away()()
	return c.Client.ApplyWriteWithPost(ctx, rev, e, op, stable)
}
func (c remote) InitializeWithPost(ctx context.Context, rev uint64, e drive.Entry, data []byte, stable bool) (drive.Entry, error) {
	defer c.away()()
	return c.Client.InitializeWithPost(ctx, rev, e, data, stable)
}
func (c remote) InitializeCreatedFile(ctx context.Context, rev uint64, e drive.Entry, data []byte, stable bool) error {
	defer c.away()()
	return c.Client.InitializeCreatedFile(ctx, rev, e, data, stable)
}

const historySize = 64

// history remembers which objects recent changes touched.
type history struct {
	moves uint64 // odd while a name is being removed, renamed or linked
	count uint64
	ids   [historySize][4]uint64
}

func (h *history) note(ids ...uint64) {
	var slot [4]uint64
	copy(slot[:], ids)
	h.ids[h.count%historySize] = slot
	h.count++
}

type lookKey struct{}

// look is one question that runs beside the changes. Its answer counts only if
// no change that touches the same objects ended in the meantime.
type look struct {
	moves, count uint64
	ids          []uint64
}

func (b *DriveBackend) beginLook(k *look) bool {
	b.names.Lock()
	defer b.names.Unlock()
	k.moves, k.count, k.ids = b.history.moves, b.history.count, nil
	return k.moves%2 == 0
}

func (b *DriveBackend) currentLook(k *look) bool {
	b.names.Lock()
	defer b.names.Unlock()
	return b.unchanged(k)
}

func (b *DriveBackend) unchanged(k *look) bool {
	h := &b.history
	if h.moves != k.moves || h.count-k.count > historySize {
		return false
	}
	for n := k.count; n < h.count; n++ {
		for _, id := range h.ids[n%historySize] {
			if id != 0 && slices.Contains(k.ids, id) {
				return false
			}
		}
	}
	return true
}

func (b *DriveBackend) enableLanes() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lanes = true
	b.client.names = &b.names
	b.client.RetryStale()
}

// handleOf returns the handle of a known name, for ordering only.
func (b *DriveBackend) handleOf(dir, name string) string {
	b.names.Lock()
	defer b.names.Unlock()
	for p := range b.aliases[b.handles[dir]] {
		return b.keys[b.paths[strings.TrimSuffix(p, "/")+"/"+name]]
	}
	return ""
}

// look waits out a short outage as Do does.
func (b *DriveBackend) look(ctx context.Context, r Request, k *look) (Result, uint32) {
	for end := time.Now().Add(outageWait); ; {
		out, code, err := b.lookOnce(ctx, r, k)
		now := time.Now().UnixNano()
		if !errors.Is(err, bridge.ErrUnreachable) {
			b.awaySince.Store(0)
			return out, code
		}
		if b.awaySince.CompareAndSwap(0, now); now-b.awaySince.Load() >= 3*int64(outageWait) {
			return out, 5
		}
		if !time.Now().Before(end) {
			return out, jukebox
		}
		select {
		case <-ctx.Done():
			return out, 5
		case <-time.After(outageWait / 20):
		}
	}
}

var errOvertaken = errors.New("a change came in between") // the caller asks again

func (b *DriveBackend) lookOnce(ctx context.Context, r Request, k *look) (out Result, code uint32, err error) {
	fail := func(err error) (Result, uint32, error) { return Result{}, backendStatus(err), err }
	b.names.Lock()
	id := b.handles[string(r.Handle)]
	var names []string
	for p := range b.aliases[id] {
		names = append(names, p)
	}
	b.names.Unlock()
	if len(r.Handle) != 32 || id == 0 {
		return out, 70, nil
	}
	k.ids = append(k.ids[:0], id)
	if r.Proc == 18 {
		return b.lookCapacity(ctx, names, id)
	}
	if r.Proc == 3 && !component(r.Name) {
		return out, 22, nil
	}
	for _, p := range names {
		gone := false
		switch r.Proc {
		case 3:
			var found drive.Lookup
			if child, parent := b.scanned(ctx, k, 3, p, id, 0, r.Name); child != nil {
				found.Child, found.Parent = child, *parent
			} else if found, err = b.client.Client.Lookup(ctx, p, id, r.Name); err != nil {
				return fail(err)
			}
			b.names.Lock()
			defer b.names.Unlock()
			if k.ids = append(k.ids, found.Child.Inode); !b.unchanged(k) {
				return out, jukebox, errOvertaken // never sent, see lanes.look
			}
			h, err := b.remember(*found.Child)
			if err != nil {
				return out, 5, nil
			}
			return Result{Entry: *found.Child, Parent: found.Parent, Handle: h}, 0, nil
		case 6:
			e, data, eof, err := b.client.Client.ReadCurrent(ctx, p, id, r.Offset, r.Count)
			if err != nil {
				return fail(err)
			}
			if gone = e == nil; !gone {
				if e.Kind != "file" {
					return out, 22, nil
				}
				return Result{Entry: *e, Handle: bytes.Clone(r.Handle), Data: data, EOF: eof}, 0, nil
			}
		case 16:
			for try := 0; !gone; try++ {
				asked := time.Now()
				at, err := b.client.Client.Inspect(ctx, p, id, "")
				if err != nil {
					return fail(err)
				}
				if at.Entry == nil {
					gone = true
					break
				}
				if at.Entry.Kind != "dir" {
					return out, 20, nil
				}
				list, err := b.client.Client.ListAtRevision(ctx, p, at.Revision)
				if errors.Is(err, bridge.ErrConflict) && try < 8 {
					continue // some change came in between, often to another folder
				}
				if err != nil {
					if errors.Is(err, bridge.ErrConflict) {
						return out, jukebox, nil
					}
					return fail(err)
				}
				b.scans.listed(k, asked, *at.Entry, list)
				return Result{Entry: *at.Entry, Handle: bytes.Clone(r.Handle), Entries: list, ByInode: true}, 0, nil
			}
		default:
			if r.Proc == 1 {
				if e, ok := b.confirmed(id); ok {
					return Result{Entry: e, Handle: bytes.Clone(r.Handle)}, 0, nil
				}
			}
			if r.Proc == 1 && p != "/" {
				b.names.Lock()
				dir := path.Dir(p)
				dirID := b.paths[dir]
				b.names.Unlock()
				if child, _ := b.scanned(ctx, k, 1, dir, dirID, id, path.Base(p)); child != nil {
					return Result{Entry: *child, Handle: bytes.Clone(r.Handle)}, 0, nil
				}
			}
			e, err := b.client.Client.Stat(ctx, p)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fail(err)
			}
			if gone = err != nil || e.Inode != id; !gone {
				out = Result{Entry: e, Handle: bytes.Clone(r.Handle)}
				if r.Proc != 5 {
					return out, 0, nil
				}
				b.names.Lock()
				defer b.names.Unlock()
				if e.Kind != "symlink" {
					return Result{}, 22, nil
				}
				if !b.safeTarget(e.Path, e.Target) || strings.HasPrefix(e.Target, "../") && b.linkDepth[id] != strings.Count(e.Path, "/") {
					return Result{}, 13, nil
				}
				out.Data = []byte(e.Target)
				return out, 0, nil
			}
		}
		if gone {
			b.names.Lock()
			if b.unchanged(k) && b.paths[p] == id {
				b.unbind(p, 1)
			}
			b.names.Unlock()
		}
	}
	return out, 70, nil
}

// Free space is a hint. macOS asks for it around every save, and the server
// still decides on each change, so a recent figure will do while there is plenty.
const (
	capacityAge    = 2 * time.Second
	capacityPlenty = 256 << 20
)

func (b *DriveBackend) lookCapacity(ctx context.Context, names []string, id uint64) (Result, uint32, error) {
	b.names.Lock()
	recent, at, room := b.capacity, b.capacityAt, b.room
	b.names.Unlock()
	if time.Since(at) < capacityAge && recent.Quota-recent.Used > capacityPlenty && !room.full {
		return Result{Capacity: recent}, 0, nil
	}
	for _, p := range names {
		got, err := b.client.Client.InspectCapacity(ctx, p, id)
		if err != nil {
			return Result{}, 5, err
		}
		if got.Entry == nil {
			continue
		}
		c := got.Capacity
		if room.on {
			if left, known, err := b.client.Client.Room(ctx); err == nil && known {
				// Programs that look first must not be promised what is refused.
				c.Used = max(c.Used, c.Quota-max(0, left))
			}
		}
		b.names.Lock()
		b.capacity, b.capacityAt = c, time.Now()
		b.names.Unlock()
		return Result{Capacity: c, Entry: *got.Entry}, 0, nil
	}
	return Result{}, 70, nil
}

// recent holds what our own last changes proved about files, at one exact
// revision. A change based on it saves the question before it. The server applies
// a change only at the revision it names, so if anyone else wrote, it refuses,
// nothing happened, and the helper asks after all.
type recent struct {
	revision uint64
	entries  map[uint64]drive.Entry
	proven   time.Time         // before our last change was sent
	told     map[uint64]uint64 // revision at which confirmed answered for a file
}

const confirmedAge = time.Second

// confirmed answers the first question about a file after a change of ours. That
// change succeeded at the revision it named, so nobody else had changed anything,
// and its reply carried these attributes. The next question goes to the server.
func (b *DriveBackend) confirmed(id uint64) (drive.Entry, bool) {
	b.names.Lock()
	defer b.names.Unlock()
	k := &b.recent
	e, ok := k.entries[id]
	if !ok || e.Kind != "file" || k.told[id] == k.revision || time.Since(k.proven) > confirmedAge || b.fence != 0 || b.paths[e.Path] != id {
		return drive.Entry{}, false
	}
	if k.told == nil || len(k.told) > 1024 {
		k.told = map[uint64]uint64{}
	}
	k.told[id] = k.revision
	return cloneAttributes(e), true
}

func (b *DriveBackend) learn(rev uint64, e *drive.Entry) {
	k := &b.recent
	if !b.lanes || rev < k.revision {
		return
	}
	if rev > k.revision || len(k.entries) > 512 || k.entries == nil {
		k.revision, k.entries = rev, map[uint64]drive.Entry{}
	}
	if e != nil && e.Inode >= 2 && e.Path != "" {
		if len(e.Xattrs) > 0 { // rare here and could be large
			delete(k.entries, e.Inode)
			return
		}
		k.entries[e.Inode] = cloneAttributes(*e)
	}
}

// advance follows our own change from one revision to the next.
func (b *DriveBackend) advance(rev uint64, proc uint32, touched uint64, post drive.Entry, sent time.Time) {
	k := &b.recent
	if !b.lanes {
		return
	}
	if k.revision == rev && k.entries != nil && proc <= 10 {
		k.revision++
		if proc == 2 || proc == 7 {
			delete(k.entries, touched)
		} // a folder keeps its path and kind, and no more is used of it
	}
	b.learn(rev+1, &post)
	k.proven = sent
}

// guess returns an entry to base a change on.
func (b *DriveBackend) guess(r Request) (uint64, drive.Entry, bool) {
	k := &b.recent
	id := b.handles[string(r.Handle)]
	e, ok := k.entries[id]
	if !b.lanes || b.asked || !ok || b.fence != 0 || k.revision == 0 || b.paths[e.Path] != id {
		return 0, drive.Entry{}, false
	}
	switch r.Proc {
	case 2, 7:
		ok = e.Kind == "file"
	case 8, 9:
		ok = e.Kind == "dir"
	default:
		ok = false
	}
	return k.revision, cloneAttributes(e), ok
}
