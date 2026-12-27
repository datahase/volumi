package drive

import (
	"encoding/json"
	"maps"
	"slices"
)

// Formats 4 and 5 are opt-in counterparts of 2 (full tree) and 3 (overlays).
// An older reader must reject either before accepting a partial receipt index.
const (
	pagedFull  = 4
	pagedDelta = 5
	pageCount  = 1024
	maxPage    = 512 << 10 // 1024 records even with maximum-length IDs
)

type receiptPage struct {
	Hash string
	Size int64
}

func (c catalog) paged() bool { return c.Format == pagedFull || c.Format == pagedDelta }
func (c catalog) delta() bool {
	return c.Format == 3 || c.Format == pagedDelta || c.Format == indexedDelta
}

// CreatePaged requires an absent directory. Never migrate or reuse an existing
// store. Recovery always goes through OpenExisting and the on-disk format.
func CreatePaged(root string, quota int64) (*Store, error) {
	return openStore(root, quota, true, true, false)
}

// A manifest always references complete pages, in revision order. Only the
// unsealed suffix remains inline. The in-memory authoritative map is complete.
func (s *Store) loadPages() error {
	c := &s.state
	if c.indexed() {
		return s.loadRuns()
	}
	if !c.paged() {
		if c.Pages != nil {
			return corrupt
		}
		return nil
	}
	if c.Revision > maxReceipts || len(c.Pages) != int(c.Revision/pageCount) || c.Receipts == nil || len(c.Receipts) != int(c.Revision%pageCount) {
		return corrupt
	}
	s.tail = maps.Clone(c.Receipts)
	for i, p := range c.Pages {
		if p.Size <= 0 || p.Size > maxPage || !validHash(p.Hash) {
			return corrupt
		}
		raw, err := s.readFile(p.Hash, p.Size)
		if err != nil || int64(len(raw)) != p.Size || digest(raw) != p.Hash {
			return corrupt
		}
		var page map[string]Receipt
		if json.Unmarshal(raw, &page) != nil || len(page) != pageCount {
			return corrupt
		}
		for id, r := range page {
			if _, duplicate := c.Receipts[id]; duplicate || r.Revision <= uint64(i*pageCount) || r.Revision > uint64((i+1)*pageCount) {
				return corrupt
			}
			c.Receipts[id] = r
		}
	}
	// recover checks all IDs, digests, revision uniqueness and completeness.
	return nil
}

// Build private candidate state only. install() syncs each newly sealed page
// before replacing the catalog. An orphan after an error remains quota charged.
func (s *Store) stagePage(next *catalog, blobs map[string][]byte, r Receipt) (map[string]Receipt, error) {
	if uint64(len(s.tail)+len(next.Pages)*pageCount+1) != next.Revision || len(s.tail) >= pageCount || !validID(r.ID) || !validHash(r.Digest) {
		return nil, corrupt
	}
	tail := maps.Clone(s.tail)
	if tail == nil {
		return nil, corrupt
	}
	tail[r.ID] = r
	if len(tail) < pageCount {
		return tail, nil
	}
	raw, err := json.Marshal(tail)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxPage {
		return nil, full
	}
	page := receiptPage{digest(raw), int64(len(raw))}
	next.Pages = append(slices.Clone(next.Pages), page)
	blobs[page.Hash] = raw
	return map[string]Receipt{}, nil
}

// A whole-store barrier reconstructs the exact receipt index, including the
// contents addressed by the page digests. File barriers independently check
// the published page bytes and the fingerprint of the on-disk catalog.
func (c catalog) verifiedTail() (map[string]Receipt, error) {
	if c.Revision > maxReceipts || len(c.Pages) != int(c.Revision/pageCount) || len(c.Receipts) != int(c.Revision) {
		return nil, corrupt
	}
	groups := make([]map[string]Receipt, len(c.Pages)+1)
	for i := range groups {
		groups[i] = make(map[string]Receipt)
	}
	for id, r := range c.Receipts {
		if r.Revision == 0 || r.Revision > c.Revision {
			return nil, corrupt
		}
		groups[(r.Revision-1)/pageCount][id] = r
	}
	for i, p := range c.Pages {
		raw, err := json.Marshal(groups[i])
		if err != nil || len(groups[i]) != pageCount || int64(len(raw)) != p.Size || digest(raw) != p.Hash {
			return nil, corrupt
		}
	}
	return groups[len(c.Pages)], nil
}
