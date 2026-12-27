package drive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

type tree struct {
	Blocks map[uint64][]string `json:"blocks,omitempty"`
	Paths  map[string]uint64
	Nodes  map[uint64]Entry
}

type catalog struct {
	Base     string `json:"base,omitempty"`
	Format   int
	Quota    int64
	Revision uint64
	Next     uint64
	Live     tree
	Previous *tree
	Pages    []receiptPage `json:"pages,omitempty"`
	Receipts map[string]Receipt
}

type envelope struct {
	State  json.RawMessage
	SHA256 string
}

type Store struct {
	ledger         *ledger
	timing         *driveTiming
	serialBarrier  bool
	catalogScratch []byte // exclusive to publish, reused after baseline verification
	pageScratch    []byte // serialized under mu, not referenced by the catalog
	tail           map[string]Receipt
	runs           [][]fence // formats 8 and 9, one per page, immutable
	receipts       receiptIndex
	base           *tree
	liveDelta      *tree // immutable, published under mu together with state
	baseSize       int64
	catalogHash    string
	catalogSize    int64
	mu             sync.Mutex
	root           string
	lock           *os.File
	state          catalog
	used           int64
	nextSweep      time.Time
	deletes        deleteBound     // journal formats only
	proven         map[string]bool // immutable blocks hashed and synced since open
	frozen         bool
	retryBarrier   bool // Only a failed, non-publishing stable check may set this.
	changed        chan struct{}
	fault          func(stage string) error
	disk           func() *uint64 // for tests, in place of diskFree
	unpacked       struct {       // see unpack
		hash   string
		inline map[string][]byte
	}
}

func private(info os.FileInfo, dir bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) {
		return false
	}
	if dir {
		return info.IsDir() && info.Mode().Perm() == 0700
	}
	return info.Mode().IsRegular() && stat.Nlink == 1 && info.Mode().Perm() == 0600
}

func syncDir(root string) error {
	f, err := os.Open(root)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// Open initializes only a missing directory. A recognized store is checked
// under its exclusive process lock before any recovery cleanup is attempted.
func Open(root string, quota int64) (*Store, error) {
	return openStore(root, quota, true, false, false)
}

// OpenExisting never initializes an empty replacement for missing state.
func OpenExisting(root string, quota int64) (*Store, error) {
	return openStore(root, quota, false, false, false)
}

func openStore(root string, quota int64, initialize, paged, journal bool) (*Store, error) {
	format := 0
	if paged {
		format = pagedFull
	}
	if journal {
		format = logFormat
	}
	return openStoreFormat(root, quota, initialize, format)
}

// A nonzero format is an opt-in one, and only ever for an absent directory.
func openStoreFormat(root string, quota int64, initialize bool, format int) (*Store, error) {
	if quota <= 0 || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return nil, invalid
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(root))
	if err != nil {
		return nil, err
	}
	root = filepath.Join(parent, filepath.Base(root))
	fresh := false
	if initialize {
		err = os.Mkdir(root, 0700)
		fresh = err == nil
		if !fresh && (format != 0 || !errors.Is(err, os.ErrExist)) {
			return nil, err
		}
	}
	info, err := os.Lstat(root)
	if err != nil || !private(info, true) {
		return nil, corrupt
	}
	flags := os.O_RDWR | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if fresh {
		flags |= os.O_CREATE | os.O_EXCL
	}
	lock, err := os.OpenFile(filepath.Join(root, "owner.lock"), flags, 0600)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			lock.Close()
		}
	}()
	info, err = lock.Stat()
	if err != nil || !private(info, false) || info.Size() != 0 {
		return nil, corrupt
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, err
	}
	s := &Store{lock: lock, root: root, serialBarrier: os.Getenv("VOLUMI_DRIVE_SERIAL") == "1"}
	if os.Getenv("VOLUMI_DRIVE_TIMING") == "1" {
		s.timing = &driveTiming{metrics: make(map[string]uint64)}
	}
	if fresh {
		initial := catalog{Format: 2, Quota: quota, Next: 3, Receipts: map[string]Receipt{},
			Live: tree{Paths: map[string]uint64{"/": 2}, Nodes: map[uint64]Entry{
				2: {Inode: 2, Kind: "dir", Mode: 0755, Links: 2, ModifiedNs: time.Now().UnixNano(), Xattrs: map[string][]byte{}},
			}},
		}
		switch format {
		case pagedFull:
			s.tail = map[string]Receipt{}
			fallthrough
		case indexedFull:
			initial.Format = format
		}
		if format == logFormat || format == markerFormat {
			err = s.initLedger(initial, format == markerFormat)
		} else {
			err = s.publish(initial, nil, nil, nil)
		}
		if err != nil {
			return nil, err
		}
	} else if err = s.recover(quota); err != nil {
		return nil, err
	}
	if err = syncDir(parent); err != nil {
		return nil, err
	}
	ok = true
	return s, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == nil {
		return nil
	}
	s.timing.report()
	err := s.lock.Close()
	s.lock = nil
	s.notifyLocked()
	return err
}

// WatchRevision subscribes to the next committed revision or a loss of
// availability. The comparison and subscription share the publication mutex.
// A nil channel means the caller should fetch status immediately.
func (s *Store) WatchRevision(revision uint64) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == nil || s.frozen || s.state.Revision != revision {
		return nil
	}
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

func (s *Store) notifyLocked() {
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

func (s *Store) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status()
}
func (s *Store) status() Status { return Status{s.state.Revision, s.used, s.state.Quota} }

func (s *Store) readFile(name string, limit int64) ([]byte, error) {
	return s.readInto(name, limit, nil)
}

func (s *Store) readInto(name string, limit int64, scratch []byte) ([]byte, error) {
	f, err := os.OpenFile(filepath.Join(s.root, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !private(info, false) || info.Size() > limit {
		return nil, corrupt
	}
	if int64(cap(scratch)) < info.Size() || scratch == nil {
		scratch = make([]byte, info.Size())
	}
	data := scratch[:info.Size()]
	if _, err = io.ReadFull(f, data); err != nil {
		return nil, err
	}
	var extra [1]byte
	if count, err := f.Read(extra[:]); count != 0 || err != io.EOF {
		return nil, corrupt
	}
	return data, nil
}

func (s *Store) blob(hash string) ([]byte, error) {
	if !validHash(hash) {
		return nil, corrupt
	}
	if s.ledger != nil {
		if ref, ok := s.ledger.packed[hash]; ok {
			return s.unpack(hash, ref)
		}
	}
	data, err := s.readFile(hash, MaxFile)
	if err != nil {
		return nil, err
	}
	if digest(data) != hash {
		return nil, corrupt
	}
	return data, nil
}

func (s *Store) recover(quota int64) error {
	raw, err := s.readFile("catalog", maxCatalog)
	if err != nil {
		return err
	}
	var record envelope
	if json.Unmarshal(raw, &record) != nil || digest(record.State) != record.SHA256 || json.Unmarshal(record.State, &s.state) != nil {
		return corrupt
	}
	s.catalogHash, s.catalogSize = digest(raw), int64(len(raw))
	if s.state.Format == logFormat || s.state.Format == markerFormat {
		if err := s.loadLedger(record.State, quota); err != nil {
			return err
		}
	}
	if err := s.loadPages(); err != nil {
		return err
	}
	if err := s.expandCatalog(); err != nil {
		return err
	}
	c := s.state
	if (c.Format != 1 && c.Format != 2 && c.Format != 3 && c.Format != logFormat && !c.paged() && !c.indexed()) || c.Quota != quota || c.Next < 3 || c.Receipts == nil ||
		!c.indexed() && (c.Revision != uint64(len(c.Receipts)) || len(c.Receipts) > maxReceipts) {
		return corrupt
	}
	seen := map[uint64]bool{}
	for id, r := range c.Receipts {
		if !validID(id) || r.ID != id || !validHash(r.Digest) || r.Revision == 0 || r.Revision > c.Revision || seen[r.Revision] {
			return corrupt
		}
		seen[r.Revision] = true
	}
	if !c.paged() && !c.indexed() && s.ledger == nil {
		if err := s.receipts.rebuild(c.Receipts); err != nil {
			return err
		}
	}
	items, err := os.ReadDir(s.root)
	if err != nil {
		return err
	}
	sizes := map[string]int64{}
	pending := false
	for _, item := range items {
		info, err := item.Info()
		if item.Name() == markerDir && s.ledger != nil && s.ledger.head.Format == markerFormat {
			if err != nil || !private(info, true) {
				return corrupt
			}
			continue
		}
		if err != nil || !private(info, false) {
			return corrupt
		}
		switch item.Name() {
		case "catalog", "owner.lock":
		case "pending":
			if info.Size() > MaxFile {
				return corrupt
			}
			pending = true
			continue
		default:
			if s.ledger != nil && isLog(item.Name()) {
				s.used += info.Size()
				continue
			}
			if _, err := s.blob(item.Name()); err != nil {
				return corrupt
			}
			sizes[item.Name()] = info.Size()
		}
		s.used += info.Size()
	}
	if s.ledger != nil {
		for k, ref := range s.ledger.packed {
			if _, found := sizes[k]; found {
				return corrupt
			}
			sizes[k] = ref.size
		}
	}
	if s.used > quota || !c.Live.valid(c, sizes) || (c.Previous != nil && !c.Previous.valid(c, sizes)) {
		return corrupt
	}
	if s.checkBlocks(c.Live) != nil || (c.Previous != nil && s.checkBlocks(*c.Previous) != nil) {
		return corrupt
	}
	if pending {
		if err := os.Remove(filepath.Join(s.root, "pending")); err != nil {
			return err
		}
	}
	return syncDir(s.root)
}

func (t tree) valid(c catalog, sizes map[string]int64) bool {
	if t.Paths["/"] != 2 || t.Nodes[2].Kind != "dir" || len(t.Paths) > maxNodes {
		return false
	}
	if c.Format == 1 && len(t.Blocks) != 0 {
		return false
	}
	counts := map[uint64]int{}
	subdirs := map[uint64]int{}
	for p, id := range t.Paths {
		node, ok := t.Nodes[id]
		if len(node.CreateVerifier) != 0 && (len(node.CreateVerifier) != 8 || node.Kind != "file") {
			return false
		}
		if !ok || !validPath(p) || id < 2 || id >= c.Next || id != node.Inode || node.Version > c.Revision || node.Xattrs == nil || node.Mode > 07777 {
			return false
		}
		if p != "/" && t.Nodes[t.Paths[path.Dir(p)]].Kind != "dir" {
			return false
		}
		counts[id]++
		switch node.Kind {
		case "file":
			if node.Size < 0 || node.Size > MaxFile || !validHash(node.Hash) {
				return false
			}
			if c.Format >= 2 && node.Size > blockSize {
				if len(t.Blocks[id]) == 0 {
					return false
				}
				break
			}
			size, ok := sizes[node.Hash]
			if !ok || size != node.Size {
				return false
			}
		case "dir":
			if p != "/" {
				subdirs[t.Paths[path.Dir(p)]]++
			}
			if counts[id] > 1 {
				return false
			}
		case "symlink":
			if counts[id] > 1 || int64(len(node.Target)) != node.Size || node.Target == "" {
				return false
			}
		default:
			return false
		}
		for key, data := range node.Xattrs {
			if len(key) == 0 || len(key) > 255 || strings.ContainsRune(key, 0) || len(data) > 65536 {
				return false
			}
		}
	}
	if len(counts) != len(t.Nodes) {
		return false
	}
	for id, n := range t.Nodes {
		// Insertions increment the persisted parent count. Check it before
		// accepting the recovered state as the basis for future updates.
		if n.Kind == "dir" && n.Links != 2+subdirs[id] {
			return false
		}
		if n.Kind != "dir" && counts[id] != n.Links {
			return false
		}
	}
	return true
}

func (s *Store) inject(stage string) error {
	if s.fault != nil {
		return s.fault(stage)
	}
	return nil
}

// install writes only to a reserved private sibling. A publication error
// fences the running instance until the authoritative catalog is reopened.
func (s *Store) install(name string, data []byte) error {
	return s.installOrdered(name, data, nil, nil)
}

// After the final blob rename, overlap its directory sync with staging the
// next catalog in the vacated pending slot. The staged file is never live
// until the predecessor barrier succeeds. Recovery already ignores pending.
// A failed directory sync fences the store even on catalog staging errors.
func (s *Store) installOrdered(name string, data []byte, prior <-chan error, start chan<- error) error {
	join := func() error {
		if prior != nil && <-prior != nil {
			s.frozen = true
			s.notifyLocked()
			return uncertain
		}
		return nil
	}
	pending := filepath.Join(s.root, "pending")
	f, err := os.OpenFile(pending, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		if e := join(); e != nil {
			return e
		}
		return err
	}
	stage := "blob"
	if name == "catalog" {
		stage = "catalog"
	}
	done := s.timing.measure(stage+"Write", int64(len(data)))
	_, err = f.Write(data)
	done()
	if err == nil {
		err = s.inject(stage + "-sync")
	}
	if err == nil {
		done = s.timing.measure(stage+"Sync", 0)
		err = f.Sync()
		done()
	}
	err = errors.Join(err, f.Close())
	if e := join(); e != nil {
		return e
	}
	if err == nil {
		err = s.inject(stage + "-rename")
	}
	if err != nil {
		if cleanup := os.Remove(pending); cleanup != nil {
			s.frozen = true
			s.notifyLocked()
		}
		return err
	}
	done = s.timing.measure(stage+"Rename", 0)
	err = os.Rename(pending, filepath.Join(s.root, name))
	done()
	if err == nil {
		err = s.inject(stage + "-directory")
	}
	if err == nil {
		syncParent := func() error {
			defer s.timing.measure(stage+"DirSync", 0)()
			return syncDir(s.root)
		}
		if start != nil {
			go func() { start <- syncParent() }()
			return nil
		}
		err = syncParent()
	}
	if err != nil {
		s.frozen = true
		s.notifyLocked()
		return uncertain
	}
	return nil
}

func encodeCatalog(next catalog) ([]byte, error) {
	state, err := json.Marshal(next)
	if err != nil {
		return nil, err
	}
	// State is already escaped, compact JSON from json.Marshal. Avoid
	// parsing the entire tree and receipt index again as a RawMessage.
	raw := make([]byte, 0, len(state)+96)
	raw = append(raw, `{"State":`...)
	raw = append(raw, state...)
	raw = append(raw, `,"SHA256":"`...)
	raw = append(raw, digest(state)...)
	return append(raw, `"}`...), nil
}

func (s *Store) publish(next catalog, blobs map[string][]byte, edits []Operation, receipt *Receipt) error {
	return s.publishContext(context.Background(), next, blobs, edits, receipt, emptying, 0)
}
func (s *Store) publishContext(ctx context.Context, next catalog, blobs map[string][]byte, edits []Operation, receipt *Receipt, why purpose, spare int64) error {
	defer s.timing.measure("publish", 0)()
	if err := s.ownerValid(); err != nil {
		return err
	}
	if s.ledger != nil {
		return s.publishLedger(ctx, next, blobs, edits, receipt, why, spare)
	}
	// Do not issue a new receipt over a missing or damaged shared baseline or page.
	// This is a pre-publication check under the exclusive owner lock.
	// An index lookup has already read and checked every run it relies on.
	for _, p := range s.state.Pages {
		if s.state.indexed() {
			break
		}
		if p.Size <= 0 || p.Size > maxPage || !validHash(p.Hash) {
			return corrupt
		}
		if s.pageScratch == nil {
			s.pageScratch = make([]byte, maxPage)
		}
		data, err := s.readInto(p.Hash, p.Size, s.pageScratch)
		if err != nil || int64(len(data)) != p.Size || digest(data) != p.Hash {
			return corrupt
		}
	}
	if s.state.delta() {
		if !validHash(s.state.Base) || s.baseSize <= 0 || s.baseSize > maxCatalog {
			return corrupt
		}
		data, err := s.readInto(s.state.Base, s.baseSize, s.catalogScratch)
		if err != nil || int64(len(data)) != s.baseSize || digest(data) != s.state.Base {
			return corrupt
		}
		s.catalogScratch = data[:0]
	}
	base, baseSize := s.base, s.baseSize
	priorCount := 0
	if base != nil {
		priorCount = len(base.Nodes)
	}
	// Reclaiming formats also replace a baseline that mostly lists removed names.
	if next.Format >= 2 && len(next.Live.Nodes) >= priorCount+baseStride || next.indexed() && len(next.Live.Nodes)+baseStride <= priorCount/2 {
		data, err := json.Marshal(next.Live)
		if err != nil {
			return err
		}
		if len(data) > maxCatalog {
			return full
		}
		if next.paged() {
			next.Format = pagedDelta
		} else if next.indexed() {
			next.Format = indexedDelta
		} else {
			next.Format = 3
		}
		next.Base = digest(data)
		if blobs == nil {
			blobs = make(map[string][]byte)
		}
		blobs[next.Base] = data
		snapshot := next.Live
		base = &snapshot
		baseSize = int64(len(data))
	}
	encode := encodeCatalog
	var pos int
	var item receiptMember
	var tail map[string]Receipt
	runs := s.runs
	if receipt != nil {
		if receipt.Revision != next.Revision {
			return corrupt
		}
		if _, ok := s.state.Receipts[receipt.ID]; ok {
			return reused
		}
		var err error
		if next.paged() || next.indexed() {
			if blobs == nil {
				blobs = map[string][]byte{}
			}
			if next.indexed() {
				tail, runs, err = s.stageRun(&next, blobs, *receipt)
			} else {
				tail, err = s.stagePage(&next, blobs, *receipt)
			}
			if err != nil {
				return err
			}
			encode = func(c catalog) ([]byte, error) { c.Receipts = tail; return encodeCatalog(c) }
		} else {
			item, err = member(*receipt)
			if err != nil {
				return err
			}
			pos = sort.Search(len(s.receipts.members), func(i int) bool { return s.receipts.members[i].id >= item.id })
			encode = func(c catalog) ([]byte, error) {
				raw, err := s.receipts.encodeInto(c, pos, item, s.catalogScratch)
				if err == nil {
					// installOrdered writes synchronously. Neither state nor the
					// receipt index retains slices into the encoded envelope.
					s.catalogScratch = raw[:0]
				}
				return raw, err
			}
		}
	}
	done := s.timing.measure("encode", 0)
	raw, overlay, err := s.encodeWith(next, base, edits, encode)
	done()
	if err != nil {
		return err
	}
	if len(raw) > maxCatalog || why == growing && int64(len(raw))+baseSize+next.owed()*jsonReceipt > maxCatalog {
		return full
	}
	// Include the old catalog and all new staged bytes until rename.
	need := int64(len(raw))
	for hash, data := range blobs {
		prior, err := s.blob(hash)
		if err == nil {
			if !bytes.Equal(prior, data) {
				return corrupt
			}
			delete(blobs, hash)
		} else if errors.Is(err, os.ErrNotExist) {
			delete(s.proven, hash) // it was missing
			need += int64(len(data))
		} else {
			return err
		}
	}
	need += spare + why.keep(s.reserve(next, int64(len(raw)), baseSize), margin(next.Quota, int64(len(raw)), baseSize))
	// A delete may still try on a full disk, because need is an upper bound.
	if need > next.Quota-s.used || why != emptying && need > s.unused(next.Quota) {
		return full
	}
	oldSize := int64(0)
	if s.state.Format != 0 {
		info, err := os.Lstat(filepath.Join(s.root, "catalog"))
		if err != nil || !private(info, false) {
			return corrupt
		}
		oldSize = info.Size()
	}
	var prior chan error
	left := len(blobs)
	for hash, data := range blobs {
		left--
		if left == 0 && !s.serialBarrier {
			prior = make(chan error, 1)
		}
		if err := s.installOrdered(hash, data, nil, prior); err != nil {
			return err
		}
		s.used += int64(len(data))
	}
	if err := s.installOrdered("catalog", raw, prior, nil); err != nil {
		return err
	}
	s.used += int64(len(raw)) - oldSize
	s.base, s.baseSize = base, baseSize
	s.catalogHash, s.catalogSize = digest(raw), int64(len(raw))
	s.runs = runs
	if receipt != nil && next.indexed() {
		next.Receipts = tail
	} else if receipt != nil {
		next.Receipts[receipt.ID] = *receipt
		if next.paged() {
			s.tail = tail
		} else {
			s.receipts.add(pos, item)
		}
	}
	s.liveDelta = overlay
	s.state = next
	s.notifyLocked()
	return nil
}

// SessionRevision samples a healthy store while the gateway excludes new
// requests. Status alone is advisory and may be available on a frozen store.
func (s *Store) SessionRevision() (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen || s.ownerValid() != nil {
		return 0, uncertain
	}
	return s.state.Revision, nil
}
