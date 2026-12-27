package drive

import (
	"net/url"
	"strconv"
)

// The authenticated caller holds Store.mu through resolution and range I/O.
// An unmatched alias is different from a missing endpoint. A conditional
// read saves response bytes only, never the permission or disk verification.
func (s *Store) currentLocked(q url.Values) (any, error) {
	p := q.Get("path")
	var cached uint64
	if q.Has("cached") {
		n, err := strconv.ParseUint(q.Get("cached"), 10, 64)
		if err != nil || n == 0 {
			return nil, invalid
		}
		cached = n
		q.Del("cached")
	}
	id, a := strconv.ParseUint(q.Get("inode"), 10, 64)
	offset, b := strconv.ParseUint(q.Get("offset"), 10, 64)
	count, c := strconv.ParseUint(q.Get("length"), 10, 32)
	if a != nil || b != nil || c != nil || id < 2 || count > 1<<20 || !validPath(p) || len(q) != 4 {
		return nil, invalid
	}
	var result struct {
		Matched bool   `json:"matched"`
		Entry   *Entry `json:"entry,omitempty"`
		Range   *Range `json:"range,omitempty"`
	}
	t := s.state.Live
	if err := t.parent(p); err != nil {
		if err == missing {
			return result, nil
		}
		return nil, err
	}
	if t.Paths[p] != id {
		return result, nil
	}
	e := t.Nodes[id]
	e.Path = p
	e.Xattrs = nil
	result.Matched = true
	result.Entry = &e
	if e.Kind != "file" {
		return result, nil
	}
	if e.Mode&0400 == 0 {
		return nil, denied
	}
	start := min(offset, uint64(e.Size))
	end := min(start+count, uint64(e.Size))
	part, err := s.fileRange(t, e, int64(start), int64(end), nil)
	if err != nil {
		return nil, err
	}
	result.Range = &Range{part, digest(part), e.Version, end == uint64(e.Size)}
	if cached != 0 && cached == e.Version {
		result.Range.Data = nil
	}
	return result, nil
}
