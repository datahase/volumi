package bridge

import (
	"context"
	"errors"
	"slices"
	"syscall"
	"time"

	"volumi.local/server/drive"
	"volumi.local/server/writequeue"
)

// budget decides before a change is saved whether the server can take it. The
// journal is strictly ordered, so one accepted write that does not fit would
// hold back everything behind it, including the deletes that make space.
//
// Every accepted change is charged with more than it can cost the server. When
// that runs out, growing changes wait until the journal drains and the server
// has counted again. Only then is the drive called full. Deletes are always
// accepted where the server keeps a reserve for them.
type budget struct {
	known    bool  // servers from before the field do not say
	reserves bool  // the server keeps room for deletes
	limited  bool  // the storage format has a lifetime change limit
	left     int64 // bytes, after every change accepted since the last count
	changes  int   // of that limit, for changes other than deletes
	removals int   // of that limit, for all
	held     int64 // of left, for writes that are accepted but not saved yet
	frames   int   // of changes, for the same
	costs    []int64
	exact    bool // counted since the last change was sent
	tight    bool // a change was refused since the last count
	counted  time.Time
}

const recountAfter = 5 * time.Second

type serverRoom struct {
	drive.Status
	Room         *int64
	ChangesLeft  *int
	RemovalsLeft *int // servers from before the reserve in older formats do not say
	Reclaims     bool `json:"unlimitedChanges"`
}

func (c *Client) roomLeft(ctx context.Context) (serverRoom, error) {
	var r serverRoom
	if err := c.request(ctx, "GET", "status?room=1", nil, &r); err != nil {
		return r, err
	}
	if r.Quota <= 0 || r.Used < 0 || r.Used > r.Quota || r.Room != nil && *r.Room > r.Quota || r.ChangesLeft != nil && *r.ChangesLeft < 0 || r.RemovalsLeft != nil && (r.ChangesLeft == nil || *r.RemovalsLeft < *r.ChangesLeft) {
		return r, ErrUpstream
	}
	return r, nil
}

const spareChanges = 1024 // to finish and to tidy up, on formats with a limit

// Room is what new files may still take. It is false when a server from before
// the question does not say.
func (c *Client) Room(ctx context.Context) (int64, bool, error) {
	r, err := c.roomLeft(ctx)
	if err != nil || r.Room == nil {
		return 0, false, err
	}
	if r.ChangesLeft != nil && *r.ChangesLeft < spareChanges {
		return 0, true, nil
	}
	return *r.Room - drive.SpareRoom(r.Quota), true, nil
}

// count replaces the estimate. The changes still in the journal stay charged.
func (b *budget) count(r serverRoom) {
	b.exact, b.tight, b.counted = true, false, time.Now()
	b.reserves, b.limited = r.Reclaims || r.RemovalsLeft != nil, r.ChangesLeft != nil
	if b.known = r.Room != nil; b.known {
		b.left = *r.Room
	}
	for _, cost := range b.costs {
		b.left -= cost
	}
	if b.limited {
		b.changes = *r.ChangesLeft
		if b.removals = b.changes; r.RemovalsLeft != nil {
			b.removals = *r.RemovalsLeft
		}
	}
}

func (b *budget) charge(cost int64) {
	b.costs = append(b.costs, cost)
	b.left -= cost
}
func (b *budget) sent(count int) {
	b.costs = slices.Clone(b.costs[count:])
	b.changes -= count
	b.removals -= count
	b.exact = false
}

// jsonLen bounds an encoded string.
func jsonLen(s string) int64 {
	n := int64(len(s))
	for i := range len(s) {
		switch b := s[i]; {
		case b < ' ' || b == '<' || b == '>' || b == '&':
			n += 5
		case b == '"' || b == '\\' || b >= 0x80:
			n++
		}
	}
	return n
}

// The server keeps a changed name in the current and in the previous tree,
// writes both beside the old catalog, and reserves as much again for deletes.
const metadataCopies = 12

const block = 32 << 10 // of the server's storage

func blockList(size int64) int64 { return 70 * (size/block + 1) }

// cost bounds what a frame can add to the server's storage. It must run before
// the frame is applied here.
func (w *WorkingSet) cost(m drive.Mutation) int64 {
	const entry = 512
	var data, meta int64
	for _, op := range m.Ops {
		meta += 2*entry + jsonLen(op.Path) + jsonLen(op.To) + jsonLen(op.Target)
		size := op.Size
		switch op.Kind {
		case "create", "replace":
			size = int64(len(op.Data))
			data += size
		case "write": // whole blocks, the former last block and one of zeros
			touched := (op.Offset+int64(len(op.Data))-1)/block - op.Offset/block + 3
			data += min(size, touched*block)
		case "truncate":
			data += min(size, 3*block)
		case "rename":
			if n := w.lookup(op.Path); n != nil {
				w.walk(n, func(name string) { meta += 2 * (jsonLen(op.Path) + jsonLen(op.To) + jsonLen(name) + 32) })
			}
			size = 0
		default:
			size = 0
		}
		if op.Kind == "setattr" {
			if n := w.lookup(op.Path); n != nil {
				size = int64(n.size)
			}
		}
		if size > block {
			meta += blockList(size)
		}
	}
	return data + data/2 + metadataCopies*meta // some formats store data as text
}

// walk visits the paths below n, relative to it.
func (w *WorkingSet) walk(n *localNode, visit func(string)) {
	var down func(*localNode, string)
	down = func(n *localNode, at string) {
		for name, id := range n.kids {
			visit(at + name)
			if kid := w.nodes[id]; kid.kind == "dir" {
				down(kid, at+name+"/")
			}
		}
	}
	down(n, "")
}

// afford returns the charge for a frame, or refuses it before it is saved.
// ErrFull asks for a retry: the journal is draining or the server counting.
// longer is what files grow by in advance, which is refused early, as new files
// are.
func (w *WorkingSet) afford(m drive.Mutation, longer int64) (int64, error) {
	cost := w.cost(m)
	b := &w.budget
	op := m.Ops[0].Kind
	need := cost
	if op == "create" || longer > 0 {
		need += longer + drive.SpareRoom(w.capacity.Quota)
	}
	removal := op == "unlink" || op == "rmdir"
	changes := b.changes
	if removal {
		changes = b.removals
	}
	if !b.known || (!b.limited || len(b.costs)+b.frames < changes) && (need <= b.left-b.held || b.reserves && removal) {
		return cost, nil
	}
	b.tight = true
	if w.offline != nil || b.exact && w.pending == 0 {
		return 0, syscall.ENOSPC
	}
	w.signal()
	return 0, writequeue.ErrFull
}

// Hold keeps room for writes that a program was told are accepted, in place of
// what was held before. macOS hides a failed COMMIT from the program, so "disk
// full" has to come before that. A forced hold is for writes accepted earlier.
func (w *WorkingSet) Hold(cost int64, frames int, force bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	b := &w.budget
	if !force && (w.closed || w.fault != nil || b.known && (cost > max(b.held, b.left) || b.limited && len(b.costs)+frames > max(len(b.costs)+b.frames, b.changes))) {
		return false
	}
	b.held, b.frames = cost, frames
	return true
}

// WriteCost bounds what these writes to one file can add to the server's
// storage. size is that of the file after them.
func (w *WorkingSet) WriteCost(size int, edits []LocalEdit) (cost int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range edits {
		cost += w.cost(drive.Mutation{Ops: fileEdit{path: e.Path, data: e.Data, offset: e.Offset, size: size, unlock: true}.ops()})
		cost += 2 * metadataCopies * blockList(int64(size)) // the file may grow before its setattr
	}
	return cost
}

// recount asks the server what is left. The caller holds the network lock.
func (w *WorkingSet) recount(ctx context.Context) {
	r, err := w.c.roomLeft(ctx)
	w.mu.Lock()
	defer w.mu.Unlock()
	if err == nil && r.Revision != w.remoteRev {
		err = ErrConflict // this Mac is the only writer
	}
	switch {
	case err == nil:
		w.capacity = r.Status
		w.budget.count(r)
	case errors.Is(err, ErrUnreachable):
		w.offline = err
	case ctx.Err() == nil:
		w.fail(err)
	}
	w.notify()
}

// short reports that deletes may have been accepted beyond the budget.
func (w *WorkingSet) short() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	b := &w.budget
	return b.known && b.reserves && (b.left < 0 || b.limited && len(b.costs) > b.changes)
}
