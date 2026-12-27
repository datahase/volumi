package drive

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// Content is immutable and shared by digest, so a delete only ever removed a
// name, and every replaced block stayed charged for good. Formats 8 and 9 give
// that space back. The older formats keep everything, because their stores may
// hold data that nobody has agreed to reclaim.
//
// A file is garbage only if neither the committed tree, the previous one, the
// baseline nor a receipt run names it. That is decided under the publication
// lock from the state whose catalog is proven to be the one on disk, after its
// directory sync. A crash in between leaves garbage for the next sweep.

// purpose decides how much of the drive a change may use. A full drive must
// still let its owner delete, and move things to the Trash, so growth stops
// first. A group counts as the most demanding change in it.
type purpose int

const (
	emptying purpose = iota // only removes names, at most once per name: may use everything
	tidying                 // renames, attributes, folders, cutting short: leaves the reserve for deletes
	growing                 // leaves that and some room to tidy up
)

func (t tree) purpose(ops []Operation) purpose {
	p := emptying
	for _, op := range ops {
		switch op.Kind {
		case "unlink", "rmdir":
		case "rename", "mkdir", "setattr", "chmod", "utimes", "setxattr", "removexattr":
			p = max(p, tidying)
		case "truncate":
			if n, ok := t.Nodes[t.Paths[op.Path]]; !ok || op.Size > n.Size {
				return growing
			}
			p = max(p, tidying)
		default:
			return growing
		}
	}
	return p
}

// The older formats end after maxReceipts changes. Growth ends this much
// earlier, and tidying at half of it.
const spareChanges = 1024

func (p purpose) changes() int {
	return maxReceipts - [...]int{0, spareChanges / 2, spareChanges}[p]
}

// margin is the room for tidying up that growth leaves beside the reserve.
func margin(quota, catalogSize, baseSize int64) int64 {
	return min(quota/32, 1<<20+catalogSize+baseSize)
}

// keep is what a change with this purpose must leave of the quota.
func (p purpose) keep(reserve, margin int64) int64 {
	return [...]int64{0, reserve, reserve + margin}[p]
}

// reserve is what emptying the whole drive can cost, one name at a time: a
// second copy of the catalog during each commit, removal marks in both overlays
// no larger than the entries they stand for, a smaller baseline, a receipt per
// name, and one merge of the small receipt runs. The older formats give nothing
// back, but there too a delete needs room for its own record.
func (s *Store) reserve(c catalog, catalogSize, baseSize int64) int64 {
	if s.ledger != nil {
		if !s.deletes.known || s.deletes.revision != c.Revision {
			s.deletes = deleteBound{c.Revision, ledgerReserve(c), true, true}
		}
		return s.deletes.bytes
	}
	if !c.indexed() {
		return 2*catalogSize + 5*baseSize + 3*c.owed()*jsonReceipt + maxPage + 256<<10
	}
	receipts := int64(len(c.Live.Paths)+runBase) * recordSize
	var small int64
	for _, p := range c.Pages {
		if p.Size < runMax*recordSize {
			small += p.Size
		}
	}
	return 2*catalogSize + 5*baseSize + small + 3*receipts + 256<<10
}

const jsonReceipt = 400 // an upper bound, for the formats that store them so

// owed is how many receipts emptying the drive can still add to an older format.
func (c catalog) owed() int64 {
	if c.indexed() {
		return 0
	}
	return int64(max(0, min(len(c.Live.Paths), maxReceipts-len(c.Receipts))))
}

// ledgerReserve bounds the log records of every delete. Each repeats the folder
// it changed and, while other links remain, the file with its block list.
func ledgerReserve(c catalog) int64 {
	left, n := c.owed(), int64(256<<10)
	var most int64
	for p := range c.Live.Paths {
		cost := c.Live.deleteCost(p)
		n += cost
		most = max(most, cost)
	}
	return min(n, 256<<10+left*most)
}

func (t tree) deleteCost(p string) int64 {
	attributes := func(e Entry) (n int64) {
		for k, v := range e.Xattrs {
			n += int64(6*len(k) + 4*len(v)/3 + 16)
		}
		return n
	}
	id := t.Paths[p]
	e := t.Nodes[id]
	cost := 1536 + int64(6*len(p)) + attributes(t.Nodes[t.Paths[path.Dir(p)]])
	if e.Kind == "file" && e.Links > 1 {
		cost += attributes(e) + int64(70*len(t.Blocks[id]))
	}
	return cost
}

// deleteBound is never less than ledgerReserve at its revision. Counting every
// name for every write would take longer than the write on a large tree.
type deleteBound struct {
	revision uint64
	bytes    int64
	known    bool
	exact    bool
}

// after carries the bound over one change, or counts again. edits is nil for
// moves, links and removals.
func (b deleteBound) after(next catalog, edits []Operation, why purpose) deleteBound {
	// Near the change limit the number of changes counts instead of the names.
	if b.known && b.revision+1 == next.Revision && next.owed() == int64(len(next.Live.Paths)) {
		b.revision, b.exact = next.Revision, false
		if why == emptying {
			return b // it can only have become less
		}
		if len(edits) > 0 && !slices.ContainsFunc(edits, func(op Operation) bool {
			e := next.Live.Nodes[next.Live.Paths[op.Path]]
			switch op.Kind {
			case "create", "mkdir", "symlink":
				b.bytes += next.Live.deleteCost(op.Path)
				return false
			}
			return op.Kind == "setxattr" || e.Kind == "file" && e.Links > 1
		}) {
			return b
		}
	}
	return deleteBound{next.Revision, ledgerReserve(next), true, true}
}

// room bounds the content and metadata that growing changes may still add. It
// leaves out the reserve and every temporary copy that a commit can need.
func (s *Store) room() int64 {
	c := s.state
	left := s.unused(c.Quota)
	n := left - s.reserve(c, s.catalogSize, s.baseSize)
	if s.ledger != nil && n < SpareRoom(c.Quota)+nearSpare && !s.deletes.exact {
		s.deletes.known = false
		n = left - s.reserve(c, s.catalogSize, s.baseSize)
	}
	n -= margin(c.Quota, s.catalogSize, s.baseSize)
	n -= 3*s.catalogSize + 2*s.baseSize + maxPage + 256<<10
	for _, p := range c.Pages {
		if c.indexed() && p.Size < runMax*recordSize {
			n -= p.Size
		}
	}
	// shortcut: the catalog has its own limit, checked with a margin that is
	// larger than what one client saves between two counts. Report it as a
	// separate number if drives with a hundred thousand names get this close.
	if c.delta() && s.catalogSize+s.baseSize > maxCatalog-32<<20 {
		return 0
	}
	return max(n, 0)
}

// unused is what is left of the quota or of the server's disk, whichever is
// less. Other programs fill the disk too, and deletes need room there as well.
func (s *Store) unused(quota int64) int64 {
	n := quota - s.used
	if disk := s.diskFree(); disk != nil {
		n = min(n, int64(min(*disk, 1<<62)))
	}
	return n
}

// diskFree excludes blocks reserved for root. nil is a failed query, not zero.
func (s *Store) diskFree() *uint64 {
	if s.disk != nil {
		return s.disk()
	}
	// The open lock is asked, so that no path is resolved again.
	var stat syscall.Statfs_t
	if syscall.Fstatfs(int(s.lock.Fd()), &stat) != nil || stat.Bsize <= 0 || stat.Bavail > stat.Blocks {
		return nil
	}
	return availableBytes(uint64(stat.Bavail), uint64(stat.Bsize))
}

// SpareRoom is kept out of the reach of new files and of files that are made
// longer in advance. macOS hears of those refusals before it holds any data.
// A WRITE comes after the program was told that all is well, so files that
// exist already may use this room to be finished. It has to hold several files
// of MaxFile that are being written when the drive fills up.
func SpareRoom(quota int64) int64 { return min(2<<30, quota/16) }

const nearSpare = 64 << 20 // count exactly from here on

// AcceptedHeader marks a change that a client accepted before it could ask, or
// one that it repeats. Refusing it for the spare room would hold it back
// forever, so only the hard limits apply.
const AcceptedHeader = "X-Volumi-Accepted"

// spare is what a change that announces a size must leave beside the reserve:
// the spare room for new files, and what a file gets longer in advance. A plain
// write announces nothing.
func (c catalog) spare(ops []Operation) (n int64) {
	starts := false
	for _, op := range ops {
		switch op.Kind {
		case "create":
			starts = true
		case "truncate":
			if e, ok := c.Live.Nodes[c.Live.Paths[op.Path]]; ok && op.Size > e.Size {
				n, starts = n+op.Size-e.Size, true
			}
		}
	}
	if starts {
		n += SpareRoom(c.Quota)
	}
	return n
}

// writable is what to show as free: what new files may still take.
func (s *Store) writable() int64 {
	if !s.state.indexed() && len(s.state.Receipts) >= growing.changes() {
		return 0
	}
	return max(0, s.room()-SpareRoom(s.state.Quota))
}

// roomNow counts again without garbage when little is left. The answer decides
// whether a client calls the drive full.
func (s *Store) roomNow() (int64, error) {
	n := s.room()
	if n < SpareRoom(s.state.Quota)+nearSpare && s.state.indexed() {
		if err := s.reclaim(); err != nil {
			return 0, err
		}
		n = s.room()
	}
	return n, nil
}

func (s *Store) reclaim() error {
	if !s.state.indexed() || s.frozen {
		return nil
	}
	if err := s.ownerValid(); err != nil {
		return err
	}
	raw, err := s.readFile("catalog", maxCatalog)
	if err != nil || digest(raw) != s.catalogHash {
		return errors.Join(corrupt, err)
	}
	live := map[string]bool{s.state.Base: true}
	for _, p := range s.state.Pages {
		live[p.Hash] = true
	}
	for _, t := range []*tree{&s.state.Live, s.state.Previous} {
		if t == nil {
			continue
		}
		for _, e := range t.Nodes {
			if e.Kind == "file" {
				for _, key := range t.parts(e) {
					live[key] = true
				}
			}
		}
	}
	items, err := os.ReadDir(s.root)
	if err != nil {
		return err
	}
	removed := false
	for _, item := range items {
		if !validHash(item.Name()) || live[item.Name()] {
			continue
		}
		info, err := item.Info()
		if err != nil || !private(info, false) {
			return errors.Join(corrupt, err)
		}
		if err := s.inject("reclaim-unlink"); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(s.root, item.Name())); err != nil {
			return err
		}
		removed = true
		delete(s.proven, item.Name())
		s.used -= info.Size()
	}
	if !removed {
		return nil
	}
	// New content must never be charged to space that a crash could take back.
	err = s.inject("reclaim-directory")
	if err == nil {
		err = syncDir(s.root)
	}
	if err != nil {
		s.frozen = true
		s.notifyLocked()
		return uncertain
	}
	return nil
}

// sweep keeps the reported free space current after changes that replace or
// remove content, for at most about a twentieth of the time. The change is
// already committed, so a failed sweep only leaves garbage behind.
func (s *Store) sweep(ops []Operation) {
	if !s.state.indexed() || time.Now().Before(s.nextSweep) {
		return
	}
	for _, op := range ops {
		switch op.Kind {
		case "write", "replace", "truncate", "rename", "unlink":
			start := time.Now()
			_ = s.reclaim()
			s.nextSweep = time.Now().Add(20 * time.Since(start))
			return
		}
	}
}

func noSpace(err error) bool { return errors.Is(err, full) || errors.Is(err, syscall.ENOSPC) }
