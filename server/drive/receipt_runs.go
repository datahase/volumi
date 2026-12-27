package drive

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"syscall"
)

// Formats 8 (full tree) and 9 (overlays) keep every receipt, but only the
// newest few in the catalog and in memory. Older ones live in immutable runs,
// each a sorted table of fixed records that covers consecutive revisions.
// Merging runs never drops a record, so an exact replay is answered however
// old it is. Older readers reject both formats before changing anything.
const (
	indexedFull  = 8
	indexedDelta = 9
	recordSize   = 72 // SHA-256(id), request digest, big-endian revision
	runBase      = 256
	runFanout    = 16
	// shortcut: runs stop merging here, so a lookup touches one more run per
	// 65,536 changes. Add a level when tens of millions of changes matter.
	runMax     = runBase * runFanout * runFanout
	fenceCount = 64
)

// A fence proves one block of a run, so that a lookup reads and checks a few
// KiB instead of trusting or hashing the file. About one byte per receipt.
type fence struct{ first, sum [sha256.Size]byte }

func (c catalog) indexed() bool { return c.Format == indexedFull || c.Format == indexedDelta }

// CreateIndexed requires an absent directory. Synthetic fixtures only.
func CreateIndexed(root string, quota int64) (*Store, error) {
	return openStoreFormat(root, quota, true, indexedFull)
}

func appendRecord(raw []byte, r Receipt) ([]byte, error) {
	sum, err := hex.DecodeString(r.Digest)
	if err != nil || len(sum) != sha256.Size || !validID(r.ID) || r.Revision == 0 {
		return nil, corrupt
	}
	key := sha256.Sum256([]byte(r.ID))
	raw = append(append(raw, key[:]...), sum...)
	return binary.BigEndian.AppendUint64(raw, r.Revision), nil
}

func sortRecords(raw []byte) []byte {
	records := make([][]byte, 0, len(raw)/recordSize)
	for r := range slices.Chunk(raw, recordSize) {
		records = append(records, r)
	}
	slices.SortFunc(records, bytes.Compare)
	return bytes.Join(records, nil)
}

func runRecords(p receiptPage) uint64 { return uint64(p.Size / recordSize) }

// checkRun accepts exactly the revisions after from, each once, by sorted key.
func checkRun(raw []byte, from uint64) ([]fence, error) {
	n := len(raw) / recordSize
	if n == 0 || len(raw)%recordSize != 0 {
		return nil, corrupt
	}
	seen := make([]bool, n)
	var last []byte
	for r := range slices.Chunk(raw, recordSize) {
		rev := binary.BigEndian.Uint64(r[2*sha256.Size:]) - from - 1
		if rev >= uint64(n) || seen[rev] || last != nil && bytes.Compare(last, r[:sha256.Size]) >= 0 {
			return nil, corrupt
		}
		seen[rev], last = true, r[:sha256.Size]
	}
	fences := make([]fence, 0, n/fenceCount)
	for block := range slices.Chunk(raw, fenceCount*recordSize) {
		fences = append(fences, fence{[sha256.Size]byte(block), sha256.Sum256(block)})
	}
	return fences, nil
}

func (s *Store) readRun(p receiptPage) ([]byte, error) {
	raw, err := s.readFile(p.Hash, p.Size)
	if err == nil && (int64(len(raw)) != p.Size || digest(raw) != p.Hash) {
		err = corrupt
	}
	return raw, err
}

func (s *Store) loadRuns() error {
	c := &s.state
	if c.Receipts == nil || len(c.Receipts) >= runBase {
		return corrupt
	}
	var from uint64
	last, same := uint64(runMax), 0
	for _, p := range c.Pages {
		n := runRecords(p)
		if !validHash(p.Hash) || p.Size%recordSize != 0 || n != runBase && n != runBase*runFanout && n != runMax || n > last {
			return corrupt
		}
		if n != last {
			last, same = n, 0
		}
		if same++; n < runMax && same >= runFanout {
			return corrupt
		}
		raw, err := s.readRun(p)
		if err != nil {
			return corrupt
		}
		fences, err := checkRun(raw, from)
		if err != nil {
			return err
		}
		s.runs = append(s.runs, fences)
		from += n
	}
	if from+uint64(len(c.Receipts)) != c.Revision {
		return corrupt
	}
	seen := map[uint64]bool{}
	for id, r := range c.Receipts {
		if !validID(id) || r.ID != id || !validHash(r.Digest) || r.Revision <= from || r.Revision > c.Revision || seen[r.Revision] {
			return corrupt
		}
		seen[r.Revision] = true
	}
	return nil
}

// receipt finds a committed mutation. Damage is an error, never an absence:
// "not found" tells a client that its request did not commit.
func (s *Store) receipt(id string) (Receipt, bool, error) {
	if r, ok := s.state.Receipts[id]; ok || !s.state.indexed() {
		return r, ok, nil
	}
	key := sha256.Sum256([]byte(id))
	for i := len(s.runs) - 1; i >= 0; i-- {
		r, ok, err := s.searchRun(s.state.Pages[i], s.runs[i], key)
		if err != nil || ok {
			r.ID = id
			return r, ok, err
		}
	}
	return Receipt{}, false, nil
}

func (s *Store) searchRun(p receiptPage, fences []fence, key [sha256.Size]byte) (r Receipt, ok bool, err error) {
	at := max(0, sort.Search(len(fences), func(i int) bool { return bytes.Compare(fences[i].first[:], key[:]) > 0 })-1)
	f, err := os.OpenFile(filepath.Join(s.root, p.Hash), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return r, false, errors.Join(corrupt, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !private(info, false) || info.Size() != p.Size {
		return r, false, corrupt
	}
	var block [fenceCount * recordSize]byte // every run is a multiple of this
	if _, err := io.ReadFull(io.NewSectionReader(f, int64(at*len(block)), int64(len(block))), block[:]); err != nil {
		return r, false, errors.Join(corrupt, err)
	}
	if sha256.Sum256(block[:]) != fences[at].sum {
		return r, false, corrupt
	}
	for rec := range slices.Chunk(block[:], recordSize) {
		if bytes.Equal(rec[:sha256.Size], key[:]) {
			return Receipt{Revision: binary.BigEndian.Uint64(rec[2*sha256.Size:]), Digest: hex.EncodeToString(rec[sha256.Size : 2*sha256.Size])}, true, nil
		}
	}
	return r, false, nil
}

// stageRun builds private candidate state only. The catalog that names a new
// run is published after the run is synced, and until then the old catalog
// still names the old runs. Merged runs are kept and stay quota charged.
func (s *Store) stageRun(next *catalog, blobs map[string][]byte, r Receipt) (map[string]Receipt, [][]fence, error) {
	tail := maps.Clone(s.state.Receipts)
	tail[r.ID] = r
	if len(tail) < runBase {
		return tail, s.runs, nil
	}
	var raw []byte
	var err error
	for _, r := range tail {
		if raw, err = appendRecord(raw, r); err != nil {
			return nil, nil, err
		}
	}
	keep := len(next.Pages)
	for size := int64(len(raw)); size < runMax*recordSize; size *= runFanout {
		from := keep - (runFanout - 1)
		if from < 0 || next.Pages[from].Size != size {
			break
		}
		for _, p := range next.Pages[from:keep] {
			old, err := s.readRun(p)
			if err != nil {
				return nil, nil, errors.Join(corrupt, err)
			}
			raw = append(raw, old...)
		}
		keep = from
	}
	raw = sortRecords(raw)
	fences, err := checkRun(raw, next.Revision-uint64(len(raw)/recordSize))
	if err != nil {
		return nil, nil, err
	}
	page := receiptPage{digest(raw), int64(len(raw))}
	next.Pages = append(slices.Clone(next.Pages[:keep]), page)
	blobs[page.Hash] = raw
	return map[string]Receipt{}, append(slices.Clone(s.runs[:keep]), fences), nil
}

// CopyToIndexed copies an exclusively owned synthetic store of format 1 to 7
// to an absent directory, under the same rules as CopyToJournal. Going back
// means reopening the untouched source, and is safe only until the copy has
// accepted a change.
func CopyToIndexed(s *Store, dst string) (*Store, error) {
	out, err := copyStore(s, dst, indexedFull, func(out *Store, c catalog) error {
		all := make([]Receipt, c.Revision)
		for _, r := range c.Receipts {
			all[r.Revision-1] = r
		}
		c.Format, c.Receipts = indexedFull, map[string]Receipt{}
		for size := runMax; size >= runBase; size /= runFanout {
			for ; len(all) >= size; all = all[size:] {
				var raw []byte
				var err error
				for _, r := range all[:size] {
					if raw, err = appendRecord(raw, r); err != nil {
						return err
					}
				}
				raw = sortRecords(raw)
				page := receiptPage{digest(raw), int64(len(raw))}
				if err := out.copyPart(map[string]bool{}, page.Hash, raw); err != nil {
					return err
				}
				c.Pages = append(c.Pages, page)
			}
		}
		for _, r := range all {
			c.Receipts[r.ID] = r
		}
		return out.publish(c, nil, nil, nil)
	})
	if err != nil {
		return nil, err
	}
	if out.state.Quota-out.used < out.reserve(out.state, out.catalogSize, out.baseSize) {
		return nil, errors.Join(full, out.Close()) // the copy could not be emptied
	}
	// Ask the copy for every old receipt, exactly as a late client would.
	for id, want := range s.state.Receipts {
		if got, ok, err := out.receipt(id); err != nil || !ok || got != want {
			return nil, errors.Join(corrupt, err, out.Close())
		}
	}
	return out, nil
}
