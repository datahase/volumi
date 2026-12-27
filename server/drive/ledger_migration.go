package drive

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
)

// CopyToJournal copies an exclusively owned synthetic store to an absent
// directory. The caller must keep both parents private and quiescent. No
// source files are changed or removed. Never switch to a destination unless
// this returns success: a failed attempt can leave an empty initial ledger,
// a partial copy, or a published but unverified checkpoint. Use a new path
// for any retry. The caller retains ownership of the open source.
func CopyToJournal(s *Store, dst string) (*Store, error) {
	// Copy remains on format 6 even when a fresh-fixture marker trial is enabled.
	return copyStore(s, dst, logFormat, func(out *Store, c catalog) error {
		c.Format = 2
		raw, err := encodeCatalog(c)
		if err != nil || len(raw) > maxCatalog {
			return full
		}
		// initLedger charges the full new head while the old one is still
		// present. Keep that transient quota check. Recount after replacement,
		// including the retained initial checkpoint and empty log.
		return out.initLedger(c, false)
	})
}

func copyStore(s *Store, dst string, format int, finish func(*Store, catalog) error) (*Store, error) {
	if s == nil || !filepath.IsAbs(dst) || filepath.Clean(dst) != dst || dst == "/" {
		return nil, invalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == nil || s.frozen || s.state.Format < 1 || s.ledger == nil && s.state.Format > pagedDelta || s.ledger != nil && format == logFormat {
		return nil, invalid
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dst))
	if err != nil {
		return nil, err
	}
	parentInfo, err := os.Stat(parent)
	if err != nil {
		return nil, err
	}
	srcInfo, err := os.Lstat(s.root)
	// Legacy stores are flat. Refuse aliases (including case variants)
	// of the source root before creating anything.
	if err != nil || !private(srcInfo, true) || os.SameFile(srcInfo, parentInfo) {
		return nil, invalid
	}
	if err := s.verifyMigrationSource(); err != nil {
		return nil, err
	}

	out, err := openStoreFormat(filepath.Join(parent, filepath.Base(dst)), s.state.Quota, true, format)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			out.Close()
		}
	}()

	// The in-memory tree and receipt map already expand overlays and pages.
	// Never edit their contents. Only format 1 needs new block maps.
	c := s.state
	c.Base, c.Pages = "", nil
	if c.Previous != nil {
		prev := *c.Previous
		c.Previous = &prev
	}
	seen := map[string]bool{}
	if out.ledger != nil {
		seen[out.ledger.head.Checkpoint] = true
	}
	for _, snapshot := range []*tree{&c.Live, c.Previous} {
		if snapshot == nil {
			continue
		}
		if c.Format == 1 {
			snapshot.Blocks = make(map[uint64][]string)
		}
		for _, node := range snapshot.Nodes {
			if node.Kind != "file" {
				continue
			}
			if c.Format == 1 && node.Size > blockSize {
				data, err := s.blob(node.Hash)
				if err != nil {
					return nil, err
				}
				for len(data) > 0 {
					part := data[:min(len(data), blockSize)]
					key := digest(part)
					if err := out.copyPart(seen, key, part); err != nil {
						return nil, err
					}
					snapshot.Blocks[node.Inode] = append(snapshot.Blocks[node.Inode], key)
					data = data[len(part):]
				}
				continue
			}
			for _, key := range snapshot.parts(node) {
				if seen[key] {
					continue
				}
				part, err := s.blob(key)
				if err != nil {
					return nil, err
				}
				if err := out.copyPart(seen, key, part); err != nil {
					return nil, err
				}
			}
		}
	}
	if err := finish(out, c); err != nil {
		return nil, err
	}
	// Reconstruct from disk without dropping the process lock. This also
	// detaches every mutable map, including receipts, from the source.
	verified := &Store{root: out.root, lock: out.lock, serialBarrier: out.serialBarrier, timing: out.timing}
	if err := verified.recover(c.Quota); err != nil {
		return nil, err
	}
	if verified.state.Revision != s.state.Revision || verified.catalogHash != out.catalogHash {
		return nil, corrupt
	}
	if err := verified.stableLocked(context.Background()); err != nil {
		return nil, err
	}
	ok = true
	return verified, nil
}

func (s *Store) copyPart(seen map[string]bool, key string, data []byte) error {
	if seen[key] {
		return nil
	}
	if int64(len(data)) > s.state.Quota-s.used {
		return full
	}
	if err := s.install(key, data); err != nil {
		return err
	}
	s.used += int64(len(data))
	seen[key] = true
	return nil
}

// Do not invoke recovery on the source: it can remove a pending file.
// Check the published bytes, including pages, baselines, and orphan blobs.
func (s *Store) verifyMigrationSource() error {
	if s.ledger != nil {
		return s.stableLocked(context.Background())
	}
	items, err := os.ReadDir(s.root)
	if err != nil {
		return err
	}
	sizes := make(map[string]int64)
	var used int64
	for _, item := range items {
		info, err := item.Info()
		if err != nil || !private(info, false) || info.Size() > s.state.Quota-used {
			return corrupt
		}
		used += info.Size()
		switch item.Name() {
		case "catalog", "owner.lock":
		default:
			if !validHash(item.Name()) {
				return corrupt
			}
			if _, err = s.blob(item.Name()); err != nil {
				return err
			}
			sizes[item.Name()] = info.Size()
		}
	}
	c := s.state
	if !c.Live.valid(c, sizes) || c.Previous != nil && !c.Previous.valid(c, sizes) {
		return corrupt
	}
	for _, snapshot := range []*tree{&c.Live, c.Previous} {
		if snapshot != nil && s.checkBlocks(*snapshot) != nil {
			return corrupt
		}
	}
	raw, err := s.readFile("catalog", maxCatalog)
	if err != nil || digest(raw) != s.catalogHash {
		return corrupt
	}
	want, err := compactCatalog(c, s.base)
	if err != nil || !bytes.Equal(raw, want) {
		return corrupt
	}
	return s.stableLocked(context.Background())
}
