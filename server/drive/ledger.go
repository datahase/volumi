package drive

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Format 6 has a constant-size commit point (catalog), an immutable checkpoint
// and one append stream. Only the byte prefix selected by the commit point is
// published. An intact but unpublished frame is NOT a receipt.
const logFormat = 6

type logHead struct {
	Format                          int
	Quota                           int64
	Revision                        uint64
	Checkpoint, File, Chain, SHA256 string
	Bytes                           int64
}
type packedRef struct {
	offset, n, size int64
	hash            string
}
type ledger struct {
	head           logHead
	sum            hash.Hash
	packed         map[string]packedRef
	checkpointSize int64
	// Tests can delay or fail the append sync independently of head staging.
	pipeline   bool
	syncAppend func(*os.File) error
}

func logName() (string, error) {
	var id [16]byte
	_, err := rand.Read(id[:])
	return "txn-" + hex.EncodeToString(id[:]), err
}
func isLog(name string) bool {
	if len(name) != 36 || !strings.HasPrefix(name, "txn-") {
		return false
	}
	_, err := hex.DecodeString(name[4:])
	return err == nil
}
func headBytes(h logHead) ([]byte, error) {
	state, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{state, digest(state)})
}

func CreateJournal(root string, quota int64) (*Store, error) {
	format := logFormat
	if os.Getenv("VOLUMI_DRIVE_MARKER") == "1" {
		format = markerFormat
	}
	return openStoreFormat(root, quota, true, format)
}

func (s *Store) initLedger(c catalog, marker bool) error {
	c.Format = 2
	raw, err := encodeCatalog(c)
	if err != nil || len(raw) > maxCatalog {
		return full
	}
	file, err := logName()
	if err != nil {
		return err
	}
	base := digest(raw)
	l := &ledger{pipeline: os.Getenv("VOLUMI_DRIVE_PIPELINE") == "1", sum: sha256.New(), packed: map[string]packedRef{}, checkpointSize: int64(len(raw))}
	l.head = logHead{Format: logFormat, Quota: c.Quota, Revision: c.Revision, Checkpoint: base, Chain: base, File: file, SHA256: digest(nil)}
	if marker {
		l.head.Format = markerFormat
	}
	h, err := headBytes(l.head)
	if err != nil {
		return err
	}
	if int64(len(raw)+len(h))+s.used > c.Quota {
		return full
	}
	if err = s.install(base, raw); err != nil {
		return err
	}
	if err = s.install(file, nil); err != nil {
		return err
	}
	if marker {
		if err = s.initMarker(l.head); err != nil {
			return err
		}
	}
	if err = s.install("catalog", h); err != nil {
		return err
	}
	s.catalogHash, s.catalogSize = digest(h), int64(len(h))
	s.used += s.catalogSize + int64(len(raw))
	c.Format = logFormat
	s.ledger, s.state = l, c
	return nil
}

func (s *Store) openLog(flags int) (*os.File, int64, error) {
	h := s.ledger.head
	f, err := os.OpenFile(filepath.Join(s.root, h.File), flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil || !private(info, false) || info.Size() < h.Bytes || info.Size() > h.Quota {
		f.Close()
		return nil, 0, corrupt
	}
	return f, info.Size(), nil
}

func (l *ledger) index(r logRecord, start, n int64, key string) error {
	for k, v := range r.Inline {
		if _, ok := l.packed[k]; ok {
			return corrupt
		}
		l.packed[k] = packedRef{start, n, int64(len(v)), key}
	}
	return nil
}

// unpack keeps the last record it checked until the next request. Blocks often
// share one, and checking a record costs far more than a block.
func (s *Store) unpack(k string, ref packedRef) ([]byte, error) {
	if s.unpacked.hash != ref.hash {
		inline, err := s.readPacked(ref)
		if err != nil {
			return nil, err
		}
		s.unpacked.hash, s.unpacked.inline = ref.hash, inline
	}
	data, ok := s.unpacked.inline[k]
	if !ok || int64(len(data)) != ref.size {
		return nil, corrupt
	}
	return data, nil
}

func (s *Store) readPacked(ref packedRef) (map[string][]byte, error) {
	f, _, err := s.openLog(os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	frame, key, n, err := readLogRecord(io.NewSectionReader(f, ref.offset, ref.n))
	if errors.Join(err, f.Close()) != nil || n != ref.n || key != ref.hash {
		return nil, corrupt
	}
	return frame.Inline, nil
}

func (s *Store) loadLedger(raw []byte, quota int64) error {
	var h logHead
	if json.Unmarshal(raw, &h) != nil || (h.Format != logFormat && h.Format != markerFormat) || h.Quota != quota || !isLog(h.File) || !validHash(h.Checkpoint) || !validHash(h.Chain) || !validHash(h.SHA256) || h.Bytes < 0 || h.Bytes > quota || h.Revision > maxReceipts {
		return corrupt
	}
	canonical, err := headBytes(h)
	if err != nil || digest(canonical) != s.catalogHash {
		return corrupt
	}
	if h.Format == markerFormat {
		if h.Revision != 0 || h.Bytes != 0 || h.Chain != h.Checkpoint || h.SHA256 != digest(nil) {
			return corrupt
		}
		if h, err = s.readMarker(h, true); err != nil {
			return err
		}
	}
	base, err := s.readFile(h.Checkpoint, maxCatalog)
	var env envelope
	var c catalog
	if err != nil || digest(base) != h.Checkpoint || json.Unmarshal(base, &env) != nil || digest(env.State) != env.SHA256 || json.Unmarshal(env.State, &c) != nil || c.Format != 2 || c.Quota != quota || c.Live.Paths == nil || c.Live.Nodes == nil || c.Receipts == nil || c.Revision != uint64(len(c.Receipts)) || c.Revision > h.Revision {
		return corrupt
	}
	l := &ledger{pipeline: os.Getenv("VOLUMI_DRIVE_PIPELINE") == "1", head: h, sum: sha256.New(), packed: map[string]packedRef{}, checkpointSize: int64(len(base))}
	s.ledger = l
	f, _, err := s.openLog(os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	reader := io.TeeReader(io.LimitReader(f, h.Bytes), l.sum)
	parent := h.Checkpoint
	var offset int64
	for offset < h.Bytes {
		r, key, n, err := readLogRecord(reader)
		if err != nil || r.Parent != parent || r.Revision != c.Revision+1 || r.Next < c.Next || r.Next-c.Next > 64 || c.Receipts[r.Receipt.ID].Revision != 0 {
			return corrupt
		}
		if r.Revision == h.Revision {
			prev := tree{Paths: maps.Clone(c.Live.Paths), Nodes: maps.Clone(c.Live.Nodes), Blocks: maps.Clone(c.Live.Blocks)}
			c.Previous = &prev
		}
		if applyLogDelta(&c.Live, r.Delta) != nil || l.index(r, offset, n, key) != nil {
			return corrupt
		}
		c.Revision, c.Next = r.Revision, r.Next
		c.Receipts[r.Receipt.ID] = r.Receipt
		offset += n
		parent = key
	}
	if c.Revision != h.Revision || parent != h.Chain || offset != h.Bytes || hex.EncodeToString(l.sum.Sum(nil)) != h.SHA256 {
		return corrupt
	}
	c.Format = logFormat
	s.state = c
	return nil
}

// A failed append may leave a suffix. Preserve the old stream and fork its
// verified committed prefix before the next publication. Count both against
// quota. Recovery never truncates a log or promotes an unacknowledged suffix.
func (s *Store) forkLog(src *os.File) (string, error) {
	h := s.ledger.head
	name, err := logName()
	if err != nil {
		return "", err
	}
	dst, err := os.OpenFile(filepath.Join(s.root, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	n, err := copyPrefix(context.Background(), io.MultiWriter(dst, hash), src, h.Bytes)
	s.used += n
	err = errors.Join(err, dst.Sync(), dst.Close())
	if err != nil || n != h.Bytes || hex.EncodeToString(hash.Sum(nil)) != h.SHA256 {
		return "", corrupt
	}
	return name, syncDir(s.root)
}

func (s *Store) appendRecord(frame []byte, h *logHead) (<-chan error, error) {
	f, size, err := s.openLog(os.O_RDWR | os.O_APPEND)
	if err != nil {
		return nil, err
	}
	if size != h.Bytes {
		name, err := s.forkLog(f)
		if err = errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
		h.File = name
		f, err = os.OpenFile(filepath.Join(s.root, name), os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return nil, err
		}
	}
	done := s.timing.measure("logAppend", int64(len(frame)))
	err = s.inject("log-write")
	if err == nil {
		var n int
		n, err = f.Write(frame)
		s.used += int64(n)
		if err == nil && n != len(frame) {
			err = io.ErrShortWrite
		}
	}
	if err == nil {
		err = s.inject("log-sync")
	}
	if err != nil {
		done()
		return nil, errors.Join(err, f.Close())
	}
	// The frame is written, and h.File is final even on the fork path.
	// Only the descriptor, timing closure and completion channel escape.
	// The publisher owns the lock until it has joined this single worker.
	syncAppend := s.ledger.syncAppend
	if syncAppend == nil {
		syncAppend = (*os.File).Sync
	}
	finish := func() error {
		defer done()
		return errors.Join(syncAppend(f), f.Close())
	}
	if h.Format == markerFormat || s.serialBarrier || !s.ledger.pipeline {
		return nil, finish()
	}
	result := make(chan error, 1)
	go func() { result <- finish() }()
	return result, nil
}

func (s *Store) publishLedger(ctx context.Context, next catalog, blobs map[string][]byte, edits []Operation, receipt *Receipt, why purpose, spare int64) error {
	l := s.ledger
	if receipt == nil || next.Revision != s.state.Revision+1 || s.state.Receipts[receipt.ID].Revision != 0 {
		return corrupt
	}
	h := l.head
	current, err := s.readFile("catalog", s.catalogSize)
	if err != nil || digest(current) != s.catalogHash {
		return corrupt
	}
	if h.Format == markerFormat && s.checkMarker(h, false) != nil {
		return corrupt
	}
	if base, err := s.readFile(h.Checkpoint, l.checkpointSize); err != nil || digest(base) != h.Checkpoint {
		return corrupt
	}
	r := logRecord{Revision: next.Revision, Next: next.Next, Receipt: *receipt, Parent: h.Chain, Delta: logDelta(s.state.Live, next.Live, edits), Inline: map[string][]byte{}}
	// Revalidate referenced external blocks on every changed inode, including
	// metadata-only operations. Inline data is covered by the prefix digest.
	checked := map[string]bool{}
	for _, node := range r.Delta.Nodes {
		if node.Kind != "file" {
			continue
		}
		for _, key := range r.Delta.parts(node) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, pending := blobs[key]; pending || checked[key] {
				continue
			}
			if _, packed := l.packed[key]; packed {
				continue
			}
			if _, err := s.blob(key); err != nil {
				return corrupt
			}
			checked[key] = true
		}
	}
	left := maxInlineBytes
	var needed int64
	for key, v := range blobs {
		prior, err := s.blob(key)
		if err == nil {
			if !bytes.Equal(prior, v) {
				return corrupt
			}
			delete(blobs, key)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		} else if len(v) <= maxInlineItemBytes && len(v) <= left && len(r.Inline) < maxInlineItems {
			if v == nil {
				v = []byte{}
			}
			r.Inline[key] = v
			left -= len(v)
			delete(blobs, key)
		} else {
			needed += int64(len(v))
		}
	}
	frame, chain, err := encodeLogRecord(r)
	if err != nil {
		return err
	}
	f, size, err := s.openLog(os.O_RDONLY)
	if err != nil {
		return err
	}
	// A damaged committed prefix cannot become the parent of a new receipt.
	// This first implementation bounds memory but still reads the prefix.
	hasher := sha256.New()
	n, readErr := copyPrefix(ctx, hasher, f, h.Bytes)
	if errors.Join(readErr, f.Close()) != nil || n != h.Bytes || hex.EncodeToString(hasher.Sum(nil)) != h.SHA256 {
		return corrupt
	}
	if size != h.Bytes {
		needed += h.Bytes
	}
	needed += int64(len(frame)) + 1024 + spare
	deletes, tidy := s.deletes.after(next, edits, why), margin(next.Quota, s.catalogSize, 0)
	unused := next.Quota - s.used
	if why != emptying { // a delete may still try on a full disk
		unused = s.unused(next.Quota)
	}
	if needed+why.keep(deletes.bytes, tidy) > unused {
		if why == emptying || deletes.exact {
			return full
		}
		deletes = deleteBound{next.Revision, ledgerReserve(next), true, true}
		if needed+why.keep(deletes.bytes, tidy) > unused {
			return full
		}
	}
	for key, v := range blobs {
		delete(s.proven, key) // it was missing
		if err := s.install(key, v); err != nil {
			return err
		}
		s.used += int64(len(v))
	}
	// No receipt is visible until the new head and its directory are synced.
	prior, err := s.appendRecord(frame, &h)
	if err != nil {
		s.frozen = true
		s.notifyLocked()
		return uncertain
	}
	l.sum.Write(frame)
	h.Bytes += int64(len(frame))
	h.Chain = chain
	h.Revision = next.Revision
	h.SHA256 = hex.EncodeToString(l.sum.Sum(nil))
	var raw []byte
	if h.Format == markerFormat {
		err = s.publishMarker(l.head, h)
	} else {
		raw, err = headBytes(h)
		if err == nil {
			// The temporary head may sync alongside the log, but installOrdered
			// joins the log sync and close before rename, even on staging errors.
			err = s.installOrdered("catalog", raw, prior, nil)
		} else if prior != nil {
			err = errors.Join(err, <-prior)
		}
	}
	if err != nil {
		s.frozen = true
		s.notifyLocked()
		return uncertain
	}
	if err = l.index(r, l.head.Bytes, int64(len(frame)), chain); err != nil {
		s.frozen = true
		s.notifyLocked()
		return uncertain
	}
	if h.Format != markerFormat {
		s.used += int64(len(raw)) - s.catalogSize
		s.catalogHash, s.catalogSize = digest(raw), int64(len(raw))
	}
	l.head = h
	next.Receipts[receipt.ID] = *receipt
	s.state, s.deletes = next, deletes
	s.notifyLocked()
	return nil
}

// Rehash the committed prefix, including all inline data. Never treat a
// trailing failed append as published. File and whole barriers use the same
// check until independently verifiable segment proofs are available.
func (s *Store) verifyLedger(ctx context.Context) error {
	h := s.ledger.head
	if h.Format == markerFormat {
		if err := s.checkMarker(h, true); err != nil {
			return err
		}
	}
	f, _, err := s.openLog(os.O_RDWR)
	if err != nil {
		return err
	}
	hasher := sha256.New()
	n, err := copyPrefix(ctx, hasher, f, h.Bytes)
	if err == nil && (n != h.Bytes || hex.EncodeToString(hasher.Sum(nil)) != h.SHA256) {
		err = corrupt
	}
	if err == nil {
		err = s.inject("stable-log")
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// Preserve a non-EOF error even if the read also produced the last byte.
func copyPrefix(ctx context.Context, dst io.Writer, src io.Reader, size int64) (int64, error) {
	buf := make([]byte, min(size, 128<<10))
	var done int64
	for done < size {
		if err := ctx.Err(); err != nil {
			return done, err
		}
		chunk := buf[:min(int64(len(buf)), size-done)]
		n, err := readLogPart(src, chunk)
		if err != nil {
			return done, err
		}
		written, err := dst.Write(chunk[:n])
		done += int64(written)
		if err != nil {
			return done, err
		}
		if written != n {
			return done, io.ErrShortWrite
		}
	}
	return done, ctx.Err()
}
