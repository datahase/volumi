// Package localstore is an isolated, synthetic storage prototype.
// It owns no listener and models a single flat namespace.
package localstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"
)

var (
	ErrInvalid   = errors.New("invalid input")
	ErrExists    = errors.New("entry already exists")
	ErrMissing   = errors.New("entry missing")
	ErrStale     = errors.New("stale revision")
	ErrReuse     = errors.New("mutation ID reused with different payload")
	ErrExpired   = errors.New("mutation ID is from a retired retry generation; outcome unavailable")
	ErrQuota     = errors.New("fixture quota exceeded")
	ErrIntegrity = errors.New("fixture integrity check failed")
	ErrBusy      = errors.New("fixture already open")
	ErrClosed    = errors.New("store closed")
	ErrUncertain = errors.New("commit outcome uncertain; reopen required")
)

const (
	maxFile     = 256 << 10
	maxQuota    = 1 << 20
	maxEntries  = 128
	maxReceipts = 256
	maxOps      = 32
	maxState    = 2 << 20
	lockName    = "volumi-fixture.lock"
	stateName   = "volumi-fixture.json"
	pendingName = "volumi-fixture.pending"
)

type Kind string

const (
	Create  Kind = "create"
	Replace Kind = "replace"
	Rename  Kind = "rename"
	Delete  Kind = "delete"
	Link    Kind = "symlink"
)

type Operation struct {
	Kind Kind
	Name string
	To   string
	Hash string
	Data []byte
}

type Mutation struct {
	ID       string
	Expected uint64
	Ops      []Operation
}

type Entry struct {
	Hash   string
	Target string
}

type Receipt struct {
	Revision uint64
	Digest   string
}

type snapshot struct {
	Version    int
	Quota      int
	Revision   uint64
	RetryFloor uint64 `json:",omitempty"`
	Entries    map[string]Entry
	Blobs      map[string][]byte
	Receipts   map[string]Receipt
}

type Store struct {
	mu       sync.Mutex
	root     string
	lock     *os.File
	state    snapshot
	frozen   bool
	testHook func(string) error
}

// CreateFixture requires a fresh absolute directory under a trusted, canonical parent.
// An interrupted initialization can leave an unrecognized directory. Use a new
// fixture in that case. Open never initializes a missing store.
func CreateFixture(root string, quota int) (*Store, error) {
	if quota <= 0 || quota > maxQuota {
		return nil, ErrInvalid
	}
	if err := canonicalParent(root); err != nil {
		return nil, err
	}
	if err := os.Mkdir(root, 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(root, lockName), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	store, err := takeLock(root, lock)
	if err != nil {
		return nil, err
	}
	initial := snapshot{Version: 1, Quota: quota, Entries: map[string]Entry{},
		Blobs: map[string][]byte{}, Receipts: map[string]Receipt{}}
	if err := store.save(initial); err != nil {
		store.Close()
		return nil, err
	}
	if err := syncDirectory(filepath.Dir(root)); err != nil {
		store.Close()
		return nil, err
	}
	return store, nil
}

// Open recognizes only an initialized fixture. It discards its own abandoned
// staging file after validating the committed state and taking the writer lock.
func Open(root string) (*Store, error) {
	if err := canonicalParent(root); err != nil {
		return nil, err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || !owned(info) {
		return nil, ErrIntegrity
	}
	lock, err := openPrivate(filepath.Join(root, lockName), os.O_RDWR)
	if err != nil {
		return nil, err
	}
	store, err := takeLock(root, lock)
	if err != nil {
		return nil, err
	}
	state, err := load(filepath.Join(root, stateName))
	if err == nil {
		err = discardPending(root)
	}
	// A prior writer can have renamed the snapshot without acknowledging
	// directory sync. Reconfirm it before returning receipts from Open.
	if err == nil {
		err = syncDirectory(root)
	}
	if err == nil {
		err = syncDirectory(filepath.Dir(root))
	}
	if err != nil {
		store.Close()
		return nil, err
	}
	store.state = state
	return store, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == nil {
		return nil
	}
	err := s.lock.Close()
	s.lock = nil
	return err
}

func (s *Store) usable() error {
	if s.lock == nil {
		return ErrClosed
	}
	if s.frozen {
		return ErrUncertain
	}
	return nil
}

func (s *Store) Revision() (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return 0, err
	}
	return s.state.Revision, nil
}

// RetryFloor returns the active generation. At zero, IDs are single names.
// After a checkpoint, use "<floor>/<name>" for new IDs.
func (s *Store) RetryFloor() (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return 0, err
	}
	return s.state.RetryFloor, nil
}

// Checkpoint discards receipts and unreferenced blobs through the current
// revision. The fixture owner must first resolve and record all outcomes
// through settledRevision. That assertion cannot be checked by the store.
// After ErrUncertain, reopen and compare RetryFloor with settledRevision.
func (s *Store) Checkpoint(settledRevision uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return err
	}
	if settledRevision != s.state.Revision {
		return ErrStale
	}
	if settledRevision == s.state.RetryFloor {
		return nil
	}
	next := s.state
	next.Version = 2
	next.RetryFloor = settledRevision
	next.Receipts = map[string]Receipt{}
	next.Blobs = map[string][]byte{}
	for _, entry := range next.Entries {
		if entry.Hash != "" {
			next.Blobs[entry.Hash] = s.state.Blobs[entry.Hash]
		}
	}
	return s.save(next)
}

func (s *Store) Receipt(id string) (Receipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return Receipt{}, err
	}
	if err := s.state.checkID(id); err != nil {
		return Receipt{}, err
	}
	receipt, ok := s.state.Receipts[id]
	if !ok {
		return Receipt{}, ErrMissing
	}
	return receipt, nil
}

func (s *Store) Lookup(name string, revision uint64) (Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookup(name, revision)
}

func (s *Store) lookup(name string, revision uint64) (Entry, error) {
	if err := s.usable(); err != nil {
		return Entry{}, err
	}
	if !validName(name) {
		return Entry{}, ErrInvalid
	}
	if revision != s.state.Revision {
		return Entry{}, ErrStale
	}
	entry, ok := s.state.Entries[name]
	if !ok {
		return Entry{}, ErrMissing
	}
	return entry, nil
}

// Read returns a copy of the exact requested range. Links are opaque metadata.
func (s *Store) Read(name string, revision uint64, off, length int) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, err := s.lookup(name, revision)
	if err != nil {
		return nil, err
	}
	if entry.Hash == "" {
		return nil, ErrInvalid
	}
	data := s.state.Blobs[entry.Hash]
	if off < 0 || length < 0 || off > len(data) || length > len(data)-off {
		return nil, ErrInvalid
	}
	return bytes.Clone(data[off : off+length]), nil
}

// Apply serializes mutation, snapshot publication and receipt as one operation.
// After ErrUncertain, close and reopen to resolve the mutation by ID.
func (s *Store) Apply(m Mutation) (Receipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return Receipt{}, err
	}
	if err := s.state.checkID(m.ID); err != nil {
		return Receipt{}, err
	}
	if len(m.Ops) == 0 || len(m.Ops) > maxOps {
		return Receipt{}, ErrInvalid
	}
	total := 0
	for _, op := range m.Ops {
		if !validOp(op) || len(op.Data) > maxQuota-total {
			return Receipt{}, ErrInvalid
		}
		total += len(op.Data)
	}
	input, err := json.Marshal(m)
	if err != nil {
		return Receipt{}, err
	}
	fingerprint := digest(input)
	if prior, ok := s.state.Receipts[m.ID]; ok {
		if prior.Digest != fingerprint {
			return Receipt{}, ErrReuse
		}
		return prior, nil
	}
	if m.Expected != s.state.Revision {
		return Receipt{}, ErrStale
	}
	if len(s.state.Receipts) >= maxReceipts || s.state.Revision == ^uint64(0) {
		return Receipt{}, ErrQuota
	}
	next := s.state
	next.Entries = maps.Clone(next.Entries)
	next.Blobs = maps.Clone(next.Blobs)
	next.Receipts = maps.Clone(next.Receipts)
	for _, op := range m.Ops {
		if err := next.apply(op); err != nil {
			return Receipt{}, err
		}
	}
	next.Revision++
	receipt := Receipt{Revision: next.Revision, Digest: fingerprint}
	next.Receipts[m.ID] = receipt
	if err := s.save(next); err != nil {
		return Receipt{}, err
	}
	return receipt, nil
}

func (s *snapshot) apply(op Operation) error {
	entry, exists := s.Entries[op.Name]
	switch op.Kind {
	case Create, Link:
		if exists {
			return ErrExists
		}
		if len(s.Entries) >= maxEntries {
			return ErrQuota
		}
	case Replace, Rename, Delete:
		if !exists {
			return ErrMissing
		}
	}
	switch op.Kind {
	case Create, Replace:
		if op.Kind == Replace && entry.Hash == "" {
			return ErrInvalid
		}
		if digest(op.Data) != op.Hash {
			return ErrIntegrity
		}
		if _, ok := s.Blobs[op.Hash]; !ok {
			used := len(op.Data)
			for _, data := range s.Blobs {
				used += len(data)
			}
			if used > s.Quota {
				return ErrQuota
			}
			s.Blobs[op.Hash] = bytes.Clone(op.Data)
		}
		s.Entries[op.Name] = Entry{Hash: op.Hash}
	case Link:
		s.Entries[op.Name] = Entry{Target: op.To}
	case Rename:
		if op.Name == op.To {
			return nil
		}
		if _, ok := s.Entries[op.To]; ok {
			return ErrExists
		}
		delete(s.Entries, op.Name)
		s.Entries[op.To] = entry
	case Delete:
		delete(s.Entries, op.Name)
	}
	return nil
}

func validOp(op Operation) bool {
	if !validName(op.Name) || len(op.Data) > maxFile || len(op.To) > 128 {
		return false
	}
	switch op.Kind {
	case Create, Replace:
		return op.To == "" && validHash(op.Hash)
	case Rename, Link:
		return validName(op.To) && op.Hash == "" && len(op.Data) == 0
	case Delete:
		return op.To == "" && op.Hash == "" && len(op.Data) == 0
	}
	return false
}

func validName(name string) bool {
	return len(name) > 0 && len(name) <= 128 && utf8.ValidString(name) &&
		name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

func (s snapshot) checkID(id string) error {
	var generation uint64
	if prefix, name, qualified := strings.Cut(id, "/"); qualified {
		parsed, err := strconv.ParseUint(prefix, 10, 64)
		if err != nil || parsed == 0 || strconv.FormatUint(parsed, 10) != prefix || !validName(name) {
			return ErrInvalid
		}
		generation = parsed
	} else if !validName(id) {
		return ErrInvalid
	}
	if generation < s.RetryFloor {
		return ErrExpired
	}
	if generation > s.RetryFloor {
		return ErrInvalid
	}
	return nil
}

func validHash(hash string) bool {
	if len(hash) != sha256.Size*2 || strings.ToLower(hash) != hash {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func canonicalParent(root string) error {
	if root == "/" || !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return ErrInvalid
	}
	parent := filepath.Dir(root)
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return err
	}
	if parent != resolved {
		return ErrInvalid
	}
	return nil
}

func owned(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Getuid())
}

func privateFile(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1 && owned(info) && info.Mode().IsRegular() && info.Mode().Perm() == 0600
}

func openPrivate(path string, flags int) (*os.File, error) {
	f, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, ErrIntegrity
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !privateFile(info) {
		f.Close()
		return nil, ErrIntegrity
	}
	return f, nil
}

func takeLock(root string, lock *os.File) (*Store, error) {
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return &Store{root: root, lock: lock}, nil
}

func discardPending(root string) error {
	path := filepath.Join(root, pendingName)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !privateFile(info) || info.Size() > maxState {
		return ErrIntegrity
	}
	return os.Remove(path)
}

func load(path string) (snapshot, error) {
	f, err := openPrivate(path, os.O_RDONLY)
	if err != nil {
		return snapshot{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxState+1))
	if err != nil {
		return snapshot{}, err
	}
	var state snapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if len(raw) > maxState || dec.Decode(&state) != nil || dec.Decode(new(any)) != io.EOF || !state.valid() {
		return snapshot{}, ErrIntegrity
	}
	return state, nil
}

func (s snapshot) valid() bool {
	if (s.Version != 1 && s.Version != 2) || (s.Version == 1) != (s.RetryFloor == 0) ||
		s.Quota <= 0 || s.Quota > maxQuota ||
		s.Entries == nil || s.Blobs == nil || s.Receipts == nil ||
		len(s.Entries) > maxEntries || len(s.Receipts) > maxReceipts ||
		s.RetryFloor > s.Revision || s.Revision-s.RetryFloor != uint64(len(s.Receipts)) {
		return false
	}
	total := 0
	for hash, data := range s.Blobs {
		total += len(data)
		if len(data) > maxFile || total > s.Quota || digest(data) != hash {
			return false
		}
	}
	for name, entry := range s.Entries {
		if !validName(name) || (entry.Target != "" && (entry.Hash != "" || !validName(entry.Target))) {
			return false
		}
		if entry.Target == "" {
			if _, ok := s.Blobs[entry.Hash]; !ok {
				return false
			}
		}
	}
	seen := map[uint64]bool{}
	for id, receipt := range s.Receipts {
		if s.checkID(id) != nil || !validHash(receipt.Digest) || receipt.Revision <= s.RetryFloor ||
			receipt.Revision > s.Revision || seen[receipt.Revision] {
			return false
		}
		seen[receipt.Revision] = true
	}
	return true
}

func (s *Store) hook(point string) error {
	if s.testHook != nil {
		return s.testHook(point)
	}
	return nil
}

func (s *Store) save(next snapshot) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if len(raw) > maxState {
		return ErrQuota
	}
	pending := filepath.Join(s.root, pendingName)
	f, err := os.OpenFile(pending, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	renameAttempted := false
	defer func() {
		if !renameAttempted {
			_ = os.Remove(pending)
		}
	}()
	_, err = f.Write(raw)
	if err == nil {
		err = s.hook("before-file-sync")
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err = errors.Join(err, closeErr); err != nil {
		return err
	}
	if err := s.hook("before-rename"); err != nil {
		return err
	}
	// Treat any error from the publication attempt as uncertain. In
	// particular, an I/O error need not establish that the old name won.
	renameAttempted = true
	err = os.Rename(pending, filepath.Join(s.root, stateName))
	if err == nil {
		err = s.hook("rename-reply")
	}
	if err == nil {
		err = s.hook("before-directory-sync")
	}
	if err == nil {
		err = syncDirectory(s.root)
	}
	if err != nil {
		s.frozen = true
		return fmt.Errorf("%w: %w", ErrUncertain, err)
	}
	s.state = next
	return nil
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
