package nfs3

import (
	"bytes"
	"container/list"
	"path"
	"reflect"
	"strings"
	"sync"
	"unicode/utf8"

	"volumi.local/server/drive"
)

// A sessionCache is scoped to one authenticated, exclusively held workspace.
// It cannot acquire or validate the hold. The caller must serialize hold
// loss/revocation and mutations with *use* of returned values. Never use the
// cache for permission to write or as evidence of COMMIT or durability.
//
// The owner invalidates BEFORE each mutation attempt (including link, rename,
// overwrite and unlink), on any error or unknown outcome, and before releasing
// the hold. Re-enable only after validating the hold and current revision,
// using a fresh local generation. No clock-based freshness or dirty entries.
type sessionCache struct {
	mu              sync.Mutex
	active          bool
	epoch, revision uint64
	sessionIndex
}

// The index moves as one unit. list.List must not be copied after use.
type sessionIndex struct {
	entries  map[string]*list.Element
	lru      *list.List
	retained int
}

const (
	sessionCacheEntries = 1024
	sessionCacheBytes   = 2 << 20
	// Charge conservatively for Go structs, strings, map/list slots and pointers.
	// Separate caps bound entry and xattr counts independent of payload length.
	// Accounting bounds content, not Go allocator fragmentation or process RSS.
	sessionEntryCharge = 768
	sessionAttrCharge  = 192
)

type sessionRecord struct {
	// A positive record uses its own entry.Path and entry.Inode. A negative
	// record uses the exact parent path, parent inode and component. The absolute
	// target path indexes either record, but is never sufficient to grant a hit.
	target       string
	entry        drive.Entry
	parent, name string
	parentID     uint64
	charge       int
}

func (c *sessionCache) clearLocked() {
	c.active = false
	c.sessionIndex = sessionIndex{}
}

func (c *sessionCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearLocked()
}

// A cleared epoch cannot be resurrected by a late response. Epoch wrap or a
// backwards workspace revision requires a new, independently validated session.
func (c *sessionCache) begin(epoch, revision uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearLocked()
	if epoch <= c.epoch {
		return false
	}
	c.epoch = epoch
	if revision < c.revision {
		return false
	}
	c.revision = revision
	c.active = true
	return true
}

func (c *sessionCache) current(epoch, revision uint64) bool {
	if !c.active || epoch != c.epoch {
		return false
	}
	if revision != c.revision {
		c.clearLocked()
		return false
	}
	return true
}

func cachePath(p string) bool {
	return len(p) <= 4096 && path.IsAbs(p) && utf8.ValidString(p) && !strings.ContainsRune(p, 0) && path.Clean(p) == p
}

// Clone string storage as well as mutable slices. A short substring must
// never retain the full wire response behind an apparently tiny entry.
func ownEntry(e drive.Entry) drive.Entry {
	e.Path = strings.Clone(e.Path)
	e.Kind = strings.Clone(e.Kind)
	e.Target = strings.Clone(e.Target)
	e.Hash = strings.Clone(e.Hash)
	if e.AccessedNs != nil {
		v := *e.AccessedNs
		e.AccessedNs = &v
	}
	e.CreateVerifier = bytes.Clone(e.CreateVerifier)
	if e.Xattrs != nil {
		attrs := make(map[string][]byte, len(e.Xattrs))
		for k, v := range e.Xattrs {
			attrs[strings.Clone(k)] = bytes.Clone(v)
		}
		e.Xattrs = attrs
	}
	return e
}

func (c *sessionCache) addLocked(item *sessionRecord) bool {
	if old := c.entries[item.target]; old != nil {
		if !reflect.DeepEqual(old.Value.(*sessionRecord), item) {
			// Two different authorities for a single pathname at a fixed revision
			// contradict the hold invariant. Drop every alias and every negative.
			c.clearLocked()
			return false
		}
		c.lru.MoveToFront(old)
		return true
	}
	for len(c.entries) >= sessionCacheEntries || c.retained+item.charge > sessionCacheBytes {
		tail := c.lru.Back()
		victim := tail.Value.(*sessionRecord)
		delete(c.entries, victim.target)
		c.lru.Remove(tail)
		c.retained -= victim.charge
	}
	if c.entries == nil {
		c.entries = make(map[string]*list.Element)
		c.lru = list.New()
	}
	c.entries[item.target] = c.lru.PushFront(item)
	c.retained += item.charge
	return true
}

func (c *sessionCache) put(epoch, revision uint64, e drive.Entry) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.current(epoch, revision) {
		return false
	}
	if !cachePath(e.Path) || e.Inode < 2 || e.Version > revision || e.Size < 0 || e.Size > drive.MaxFile || e.Mode > 07777 || e.Links <= 0 ||
		(e.Kind != "file" && e.Kind != "dir" && e.Kind != "symlink") || (len(e.CreateVerifier) != 0 && (e.Kind != "file" || len(e.CreateVerifier) != 8)) {
		c.clearLocked()
		return false
	}
	if len(e.Xattrs) > 64 || len(e.Target) > 4096 || len(e.Hash) > 64 {
		return false
	}
	charge := sessionEntryCharge + len(e.Path) + len(e.Hash) + len(e.Kind) + len(e.Target) + len(e.CreateVerifier)
	for k, v := range e.Xattrs {
		if len(k) > sessionCacheBytes-charge {
			return false
		}
		charge += len(k)
		if len(v) > sessionCacheBytes-charge-sessionAttrCharge {
			return false
		}
		charge += len(v) + sessionAttrCharge
	}
	e = ownEntry(e)
	return c.addLocked(&sessionRecord{target: e.Path, entry: e, charge: charge})
}

func (c *sessionCache) get(epoch, revision uint64, p string, inode uint64) (drive.Entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.current(epoch, revision) || inode < 2 {
		return drive.Entry{}, false
	}
	el := c.entries[p]
	if el == nil {
		return drive.Entry{}, false
	}
	e := el.Value.(*sessionRecord).entry
	if e.Inode != inode {
		return drive.Entry{}, false
	}
	c.lru.MoveToFront(el)
	return cloneAttributes(e), true
}

// Admit ONLY an authoritative missing child in a matched, searchable parent.
// A transport error, a missing endpoint or an unmatched parent is never ENOENT.
func (c *sessionCache) putNegative(epoch, revision uint64, parent string, inode uint64, name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.current(epoch, revision) || inode < 2 || !cachePath(parent) || !component(name) {
		return false
	}
	target := path.Join(parent, name)
	if len(target) > 4096 {
		return false
	}
	return c.addLocked(&sessionRecord{target: target, parent: strings.Clone(parent), parentID: inode, name: strings.Clone(name),
		charge: sessionEntryCharge + len(target) + len(parent) + len(name)})
}

func (c *sessionCache) negative(epoch, revision uint64, parent string, inode uint64, name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.current(epoch, revision) || inode < 2 || !cachePath(parent) || !component(name) {
		return false
	}
	el := c.entries[path.Join(parent, name)]
	if el == nil {
		return false
	}
	rec := el.Value.(*sessionRecord)
	if rec.parentID != inode || rec.parent != parent || rec.name != name {
		return false
	}
	c.lru.MoveToFront(el)
	return true
}
