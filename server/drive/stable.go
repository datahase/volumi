package drive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
)

type stableEvidence struct {
	Revision uint64 `json:"revision"`
	Stable   bool   `json:"stable"`
}

// stableLocked runs under the publication lock. A successful response only
// records OS Sync completion at this revision, not power-loss survival.
func (s *Store) stableLocked(ctx context.Context) error {
	return s.syncScopeLocked(ctx, 0)
}

// Nonzero scope covers one live file, including all its hard links. Only
// the whole-store barrier can certify recovery or allow disconnect.
func (s *Store) syncScopeLocked(ctx context.Context, inode uint64) error {
	return s.syncNewLocked(ctx, inode, nil)
}

// syncNewLocked skips blocks in proven. Every mutation needs a barrier, and
// one that hashed all large files again would cost more with every file.
func (s *Store) syncNewLocked(ctx context.Context, inode uint64, proven map[string]bool) error {
	if inode == 0 {
		defer s.timing.measure("wholeBarrier", 0)()
	} else {
		defer s.timing.measure("fileBarrier", 0)()
	}
	if err := s.ownerValid(); err != nil {
		return err
	}
	seen := make(map[string]int64)
	for _, snapshot := range []*tree{&s.state.Live, s.state.Previous} {
		if snapshot == nil {
			continue
		}
		nodes := snapshot.Nodes
		if inode != 0 {
			if snapshot != &s.state.Live {
				break
			}
			nodes = map[uint64]Entry{inode: snapshot.Nodes[inode]}
		}
		for _, e := range nodes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if e.Kind != "file" {
				continue
			}
			if !validHash(e.Hash) || e.Size < 0 || e.Size > MaxFile {
				return corrupt
			}
			parts := snapshot.parts(e)
			for i, key := range parts {
				size := e.Size
				if len(parts) > 1 {
					size = min(int64(blockSize), e.Size-int64(i)*blockSize)
				}
				if prev, ok := seen[key]; ok && prev != size {
					return corrupt
				}
				seen[key] = size
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if l := s.ledger; l != nil {
		for k, size := range seen {
			if ref, ok := l.packed[k]; ok {
				if ref.size != size {
					return corrupt
				}
				delete(seen, k)
			}
		}
		if err := s.verifyLedger(ctx); err != nil {
			return err
		}
		maps.DeleteFunc(seen, func(k string, _ int64) bool { return proven[k] })
		seen[l.head.Checkpoint] = l.checkpointSize
	}
	pages := s.state.Pages
	if s.state.indexed() {
		// Runs and blocks only accumulate, so the same rule applies.
		maps.DeleteFunc(seen, func(k string, _ int64) bool { return proven[k] })
		pages = slices.DeleteFunc(slices.Clone(pages), func(p receiptPage) bool { return proven[p.Hash] })
	}
	if err := s.syncImmutable(ctx, seen, pages); err != nil {
		return err
	}
	// File commits compare disk with the exact bytes published or opened.
	// A whole-store barrier additionally reconstructs the current catalog.
	hash, size := s.catalogHash, s.catalogSize
	if inode == 0 && s.ledger == nil {
		raw, err := compactCatalog(s.state, s.base)
		if err != nil {
			return err
		}
		hash, size = digest(raw), int64(len(raw))
	}
	if err := s.syncChecked("catalog", size, hash, "stable-catalog"); err != nil {
		return err
	}
	if err := s.inject("stable-directory"); err != nil {
		return err
	}
	defer s.timing.measure("barrierDirSync", 0)()
	if err := syncDir(s.root); err != nil {
		return err
	}
	if s.ledger != nil || s.state.indexed() {
		if s.proven == nil {
			s.proven = map[string]bool{}
		}
		for k := range seen {
			s.proven[k] = true
		}
		for _, p := range pages {
			s.proven[p.Hash] = true
		}
	}
	return nil
}

// The blocks, receipt pages and baseline are immutable and independent.
// Join every sync before checking the catalog. Preserve deterministic order
// for fault injection, and as a benchmark control. Equal hashes may refer
// to one backing object in more than one role, so use the original serial
// checks in that case.
func (s *Store) syncImmutable(ctx context.Context, seen map[string]int64, pages []receiptPage) error {
	if !s.serialBarrier && s.fault == nil && (s.state.delta() || len(pages) > 0) {
		roles := make(map[string]string, len(pages)+1)
		batch := maps.Clone(seen)
		add := func(key string, size int64, stage string) {
			roles[key] = stage
			batch[key] = size
		}
		count := len(seen) + len(pages)
		for _, p := range pages {
			add(p.Hash, p.Size, "stable-page")
		}
		if s.state.delta() {
			count++
			add(s.state.Base, s.baseSize, "stable-base")
		}
		if len(batch) == count && count > 1 {
			return parallelSync(ctx, batch, func(key string) error {
				stage := roles[key]
				if stage == "" {
					stage = "stable-blob"
				}
				return s.syncChecked(key, batch[key], key, stage)
			})
		}
	}
	if err := s.syncBlocks(ctx, seen); err != nil {
		return err
	}
	for _, p := range pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.syncChecked(p.Hash, p.Size, p.Hash, "stable-page"); err != nil {
			return err
		}
	}
	if s.state.delta() {
		if err := s.syncChecked(s.state.Base, s.baseSize, s.state.Base, "stable-base"); err != nil {
			return err
		}
	}

	return nil
}

// Hash and sync the same descriptor. Stream blobs to limit transient memory.
func (s *Store) syncChecked(name string, size int64, hash, stage string) (result error) {
	f, err := os.OpenFile(filepath.Join(s.root, name), os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !private(info, false) || info.Size() != size {
		return corrupt
	}
	done := s.timing.measure(stage+"Verify", size)
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, size+1))
	if err != nil {
		return err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != hash {
		return corrupt
	}
	done()
	if err := s.inject(stage); err != nil {
		return err
	}
	defer s.timing.measure(stage+"Sync", 0)()
	return f.Sync()
}

// Sync disjoint immutable files concurrently. Keep the publication lock and
// join every worker before touching the catalog, even on cancellation.
func (s *Store) syncBlocks(ctx context.Context, seen map[string]int64) error {
	if len(seen) < 16 || s.fault != nil {
		for key, size := range seen {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.syncChecked(key, size, key, "stable-blob"); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	return parallelSync(ctx, seen, func(key string) error { return s.syncChecked(key, seen[key], key, "stable-blob") })
}

func parallelSync(ctx context.Context, seen map[string]int64, check func(string) error) error {
	// Cancel queued work without discarding failures of already running I/O.
	failures := make(chan error, 6)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	jobs := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for key := range jobs {
				if ctx.Err() != nil {
					return
				}
				if err := check(key); err != nil {
					failures <- err
					cancel(err)
					return
				}
			}
		}()
	}
send:
	for key := range seen {
		select {
		case jobs <- key:
		case <-ctx.Done():
			break send
		}
	}
	close(jobs)
	wg.Wait()
	close(failures)
	var all []error
	for err := range failures {
		all = append(all, err)
	}
	if len(all) > 0 {
		return errors.Join(all...)
	}
	return context.Cause(ctx)
}

// VerifyStable verifies a stopped server's store under its existing exclusive
// owner lock. It never recovers a frozen live session or changes a revision.
func (s *Store) VerifyStable(ctx context.Context, expected uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == nil || s.frozen {
		return uncertain
	}
	if s.state.Revision != expected {
		return stale
	}
	return s.stableLocked(ctx)
}

func (s *Store) ownerValid() error {
	if s.lock == nil {
		return corrupt
	}
	dir, err := os.Lstat(s.root)
	if err != nil || !private(dir, true) {
		return corrupt
	}
	held, err := s.lock.Stat()
	if err != nil {
		return err
	}
	live, err := os.Lstat(filepath.Join(s.root, "owner.lock"))
	if err != nil || !private(live, false) || live.Size() != 0 || !os.SameFile(live, held) {
		return corrupt
	}
	return nil
}
