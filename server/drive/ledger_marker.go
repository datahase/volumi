package drive

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Format 7 freezes the catalog bootstrap. The only commit point is the name
// of a previously synced, empty file in a dedicated private directory.
// Exactly one canonical name must exist. No scan for a "best" revision, no
// fallback to the bootstrap or a valid-looking uncommitted log suffix.
const markerFormat = 7
const markerDir = "commit"

func markerName(h logHead) string {
	// Fixed-width lowercase ASCII keeps the 249-byte name unambiguous on
	// case-insensitive filesystems. Checksum also binds quota and checkpoint.
	fields := fmt.Sprintf("m%08x%016x%s%s%s", h.Revision, h.Bytes, h.File[4:], h.Chain, h.SHA256)
	return fields + digest([]byte(fmt.Sprintf("volumi-7/%d/%s/%s", h.Quota, h.Checkpoint, fields)))
}

func parseMarker(base logHead, name string) (logHead, error) {
	if len(name) != 249 || name[0] != 'm' {
		return logHead{}, corrupt
	}
	rev, err := strconv.ParseUint(name[1:9], 16, 32)
	if err != nil || rev > maxReceipts {
		return logHead{}, corrupt
	}
	n, err := strconv.ParseInt(name[9:25], 16, 64)
	if err != nil || n < 0 || n > base.Quota {
		return logHead{}, corrupt
	}
	h := base
	h.Revision, h.Bytes = rev, n
	h.File, h.Chain, h.SHA256 = "txn-"+name[25:57], name[57:121], name[121:185]
	if !isLog(h.File) || h.File != strings.ToLower(h.File) || !validHash(h.Chain) || !validHash(h.SHA256) || markerName(h) != name {
		return logHead{}, corrupt
	}
	return h, nil
}

func (s *Store) initMarker(h logHead) error {
	dir := filepath.Join(s.root, markerDir)
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, markerName(h)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if err = errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	// The later bootstrap installation also syncs the root directory.
	return syncDir(dir)
}

// The caller holds the store lock. The parent remains private and quiescent,
// as for catalog publication. Never follow a replacement or accept ambiguity.
func (s *Store) readMarker(base logHead, barrier bool) (h logHead, err error) {
	dir := filepath.Join(s.root, markerDir)
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return h, err
	}
	defer func() { err = errors.Join(err, d.Close()) }()
	info, err := d.Stat()
	if err != nil || !private(info, true) {
		return h, corrupt
	}
	names, err := d.Readdirnames(2)
	if err != nil || len(names) != 1 {
		return h, corrupt
	}
	h, err = parseMarker(base, names[0])
	if err != nil {
		return h, err
	}
	info, err = os.Lstat(filepath.Join(dir, names[0]))
	if err != nil || !private(info, false) || info.Size() != 0 {
		return h, corrupt
	}
	if barrier {
		err = d.Sync()
	}
	return h, err
}

func (s *Store) checkMarker(h logHead, barrier bool) error {
	found, err := s.readMarker(h, barrier)
	if err == nil && found != h {
		return corrupt
	}
	return err
}

func (s *Store) publishMarker(old, next logHead) error {
	// No data bytes of the marker ever change. The append is already synced
	// and closed. Persist the new name before making the receipt observable.
	dir := filepath.Join(s.root, markerDir)
	if err := s.inject("marker-rename"); err != nil {
		return err
	}
	if s.ownerValid() != nil || s.checkMarker(old, false) != nil {
		return corrupt
	}
	done := s.timing.measure("markerRename", 0)
	err := os.Rename(filepath.Join(dir, markerName(old)), filepath.Join(dir, markerName(next)))
	done()
	if err != nil {
		return err
	}
	if err = s.inject("marker-directory"); err != nil {
		return err
	}
	defer s.timing.measure("markerDirSync", 0)()
	if s.ownerValid() != nil {
		return corrupt
	}
	return s.checkMarker(next, true)
}
