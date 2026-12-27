package drive

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// CopyTo copies an exclusively owned store, receipts included, to an absent
// directory and returns the copy after a full check from disk. The format stays
// the same. It never changes the source or an existing directory. What an
// interrupted copy leaves behind has no catalog and does not open.
func (s *Store) CopyTo(dst string) (*Store, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == nil || s.frozen || s.state.Format == markerFormat || !filepath.IsAbs(dst) || filepath.Clean(dst) != dst {
		return nil, invalid
	}
	if err := s.ownerValid(); err != nil {
		return nil, err
	}
	items, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	if err := os.Mkdir(dst, 0700); err != nil {
		return nil, err
	}
	for _, item := range items {
		if name := item.Name(); name != "catalog" && name != "owner.lock" && name != "pending" {
			if err := s.copyFile(dst, name); err != nil {
				return nil, err
			}
		}
	}
	lock, err := os.OpenFile(filepath.Join(dst, "owner.lock"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(lock.Close(), syncDir(dst), s.copyFile(dst, "catalog")); err != nil {
		return nil, err
	}
	out, err := OpenExisting(dst, s.state.Quota)
	if err != nil {
		return nil, err
	}
	if out.catalogHash != s.catalogHash || out.status() != s.status() {
		out.Close()
		return nil, corrupt
	}
	return out, nil
}

func (s *Store) copyFile(dst, name string) error {
	in, err := os.OpenFile(filepath.Join(s.root, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil || !private(info, false) {
		return errors.Join(corrupt, err)
	}
	out, err := os.OpenFile(filepath.Join(dst, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	return errors.Join(err, out.Close())
}
