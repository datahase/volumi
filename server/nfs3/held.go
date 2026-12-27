package nfs3

import (
	"context"
	"path"
	"strings"

	"volumi.local/server/drive"
)

// All access, including cache hit consumption, is serialized by DriveBackend.mu.
// Membership is independent of attribute eviction. Each tracked directory
// starts as a full revision-bound listing or a newly committed empty mkdir.
type heldView struct {
	sessionCache
	capacity               drive.Status
	names                  heldNames
	hits, negatives, reads uint64
}

func (b *DriveBackend) HeldStats() (uint64, uint64, uint64, int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v := &b.view
	return v.hits, v.negatives, v.reads, v.retained + v.names.bytes, v.names.rootCount()
}
func (v *heldView) reset() {
	v.invalidate()
	v.names = heldNames{}
	v.capacity = drive.Status{}
}
func (v *heldView) save(e drive.Entry) {
	if v.active {
		// NFS attributes exclude xattrs, as do current/list projections.
		e.Xattrs = nil
		v.put(v.epoch, v.revision, e)
	}
}
func (v *heldView) fetch(p string, id uint64) (drive.Entry, bool) {
	if v.active {
		if e, ok := v.get(v.epoch, v.revision, p, id); ok {
			v.hits++
			return e, true
		}
	}
	return drive.Entry{}, false
}
func (v *heldView) child(parent drive.Entry, name string) (drive.Entry, bool, bool) {
	if !v.active || parent.Kind != "dir" || parent.Mode&0100 == 0 || !component(name) {
		return drive.Entry{}, false, false
	}
	p := path.Join(parent.Path, name)
	if el := v.entries[p]; el != nil {
		if e, ok := v.fetch(p, el.Value.(*sessionRecord).entry.Inode); ok {
			return e, true, true
		}
	}
	if v.names.absent(v.revision, parent, name) || v.negative(v.epoch, v.revision, parent.Path, parent.Inode, name) {
		v.negatives++
		return drive.Entry{}, false, true
	}
	return drive.Entry{}, false, false
}
func (b *DriveBackend) preload(ctx context.Context, root drive.Entry, rev uint64) {
	v := &b.view
	if !v.begin(1, rev) {
		return
	}
	v.save(root)
	if root.Mode&0500 != 0500 {
		return
	}
	entries, err := b.client.ListAtRevision(ctx, "/", rev)
	if err != nil || len(entries) > sessionCacheEntries {
		return
	}
	v.names.revision = rev
	v.names.seed(root)
	for _, e := range entries {
		v.names.include(e.Path)
		v.save(e)
	}
}

// Detach the entire bounded LRU before submission, then retain unrelated
// records only after exact consecutive publication under the same hold.
// Moving map and list pointers avoids an O(n) copy per metadata edit.
type heldIndex struct {
	sessionIndex
	revision uint64
}

func (v *heldView) snapshotIndex(rev uint64) heldIndex {
	if !v.active || v.revision != rev {
		return heldIndex{}
	}
	return heldIndex{v.sessionIndex, rev}
}
func (i *heldIndex) forget(p string) {
	if el := i.entries[p]; el != nil {
		i.retained -= el.Value.(*sessionRecord).charge
		delete(i.entries, p)
		i.lru.Remove(el)
	}
}
func (v *heldView) restoreIndex(i heldIndex) {
	if v.active && v.revision > 0 && i.revision == v.revision-1 {
		v.sessionIndex = i.sessionIndex
	}
}
func (b *DriveBackend) afterPost(rev uint64, post drive.Entry, names heldNames, prior heldIndex, createdDirectory bool) {
	v := &b.view
	if !b.client.Held() || !v.begin(v.epoch+1, rev) {
		return
	}
	parent, capacity := b.client.HeldPost(rev)
	if parent.Inode >= 2 {
		if post.Kind == "file" || createdDirectory {
			// New files change their parent. File edits can change every
			// hard-link alias. Existing directory edits may affect search
			// permission anywhere below them, so never retain their index.
			prior.forget(parent.Path)
			prior.forget(post.Path)
			if post.Links > 1 && post.Kind == "file" {
				for p, el := range prior.entries {
					if el.Value.(*sessionRecord).entry.Inode == post.Inode {
						prior.forget(p)
					}
				}
			}
			v.restoreIndex(prior)
			b.commits.CarriedAttributes += uint64(len(v.entries))
		}
		v.save(parent)
		v.capacity = capacity
	}
	v.save(post)
	if !v.active || post.Inode < 2 || post.Version != rev || !cachePath(post.Path) {
		return
	}
	v.restoreNames(names)
	v.names.include(post.Path)
	// The caller asserts that this exact request was a successful MKDIR.
	// A directory returned by SETATTR or RENAME can already contain files.
	if createdDirectory && post.Kind == "dir" && post.Path != "/" {
		v.names.seed(post)
	}
}

// A name is retained only while every sibling is represented. Evict whole
// directories, never individual children: a partial set would invent ENOENT.
// Keep this budget separate from the attribute LRU and include its charge in
// HeldStats. The charge bounds retained content, not allocator overhead.
const (
	heldDirectoryLimit = 128
	heldNameLimit      = 512 << 10
	directoryCharge    = 384
	memberCharge       = 96
)

type directoryNames struct {
	inode, created uint64
	bytes          int
	children       map[string]bool
}

type heldNames struct {
	revision uint64
	sequence uint64
	bytes    int
	dirs     map[string]*directoryNames
}

func (n *heldNames) rootCount() int {
	if d := n.dirs["/"]; d != nil {
		return len(d.children)
	}
	return 0
}

// Transfer sole ownership under DriveBackend.mu. The caller immediately
// resets the visible view and reinstalls this set only on a successful
// consecutive publication that cannot remove, move or replace names.
func (v *heldView) snapshotNames() heldNames {
	if !v.active || v.names.revision != v.revision {
		return heldNames{}
	}
	return v.names
}

func (v *heldView) restoreNames(n heldNames) {
	if !v.active || v.revision == 0 {
		return
	}
	if n.revision != v.revision-1 {
		n = heldNames{}
	}
	n.revision = v.revision
	v.names = n
}

func (n *heldNames) absent(rev uint64, parent drive.Entry, name string) bool {
	d := n.dirs[parent.Path]
	return n.revision == rev && d != nil && d.inode == parent.Inode && !d.children[name]
}

func (n *heldNames) drop(p string) {
	if d := n.dirs[p]; d != nil {
		n.bytes -= d.bytes
		delete(n.dirs, p)
	}
}

func (n *heldNames) reserve(extra int, keep string, newDir bool) bool {
	for n.bytes+extra > heldNameLimit || newDir && len(n.dirs) >= heldDirectoryLimit {
		// Keep the root negative index and the currently changing directory
		// unless its own contents overflow. Prefer recently created folders.
		victim := ""
		for p, d := range n.dirs {
			if p != "/" && p != keep && (victim == "" || d.created < n.dirs[victim].created) {
				victim = p
			}
		}
		if victim == "" {
			return false
		}
		n.drop(victim)
	}
	return true
}

func (n *heldNames) seed(e drive.Entry) {
	cost := directoryCharge + len(e.Path)
	if !cachePath(e.Path) || e.Kind != "dir" || e.Inode < 2 || e.Version > n.revision ||
		n.dirs[e.Path] != nil || !n.reserve(cost, e.Path, true) {
		return
	}
	if n.dirs == nil {
		n.dirs = make(map[string]*directoryNames)
	}
	// A preload can seed many directories at one revision. Using revision
	// as age made the eviction order depend on Go map iteration.
	n.sequence++
	n.dirs[strings.Clone(e.Path)] = &directoryNames{inode: e.Inode, created: n.sequence, bytes: cost, children: make(map[string]bool)}
	n.bytes += cost
}

func (n *heldNames) include(p string) {
	if p == "/" {
		return
	}
	parent, name := path.Dir(p), path.Base(p)
	d := n.dirs[parent]
	if d == nil || d.children[name] {
		return
	}
	cost := memberCharge + len(name)
	if !component(name) || len(d.children) >= sessionCacheEntries || !n.reserve(cost, parent, false) {
		n.drop(parent)
		return
	}
	d.children[strings.Clone(name)] = true
	d.bytes += cost
	n.bytes += cost
}
