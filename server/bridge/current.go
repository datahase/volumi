package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"strconv"

	"volumi.local/server/drive"
)

// Hint only. Search a bounded portion of the existing LRU. A miss costs
// response bytes, never a second network round trip. Keep a reference to
// the immutable payload until the conditional response has been checked.
func (q *cleanCache) candidate(id, off uint64, count uint32) cleanRange {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for el := q.lru.Front(); el != nil && n < 64; el = el.Next() {
		n++
		r := el.Value.(cleanRange)
		k := r.key
		// A complete image also satisfies a shorter or nonzero-offset read.
		// Slice the immutable bytes in place, with no extra persistent entry.
		// ReadCurrent still validates the exact range against the server.
		if k.inode == id && k.offset == 0 && int64(k.length) == k.size &&
			off < uint64(k.size) && count > 0 {
			n := min(int(count), k.length-int(off))
			r.key.offset, r.key.length = int64(off), n
			r.data = r.data[int(off) : int(off)+n]
			q.lru.MoveToFront(el)
			return r
		}
		if k.inode == id && uint64(k.offset) == off && int64(k.length) == min(int64(count), k.size-k.offset) {
			q.lru.MoveToFront(el)
			return r
		}
	}
	return cleanRange{}
}

// ReadCurrent resolves one handle alias and a bounded range atomically.
// A nil entry and nil error mean only that this alias no longer matches.
func (c *Client) ReadCurrent(ctx context.Context, name string, id, offset uint64, count uint32) (*drive.Entry, []byte, bool, error) {
	if count > 1<<20 || id < 2 {
		return nil, nil, false, os.ErrInvalid
	}
	q := url.Values{"path": {name}, "inode": {strconv.FormatUint(id, 10)}, "offset": {strconv.FormatUint(offset, 10)}, "length": {strconv.FormatUint(uint64(count), 10)}}
	prior := c.cache.candidate(id, offset, count)
	if prior.data != nil {
		q.Set("cached", strconv.FormatUint(prior.key.version, 10))
	}
	var r struct {
		Matched *bool
		Entry   *drive.Entry
		Range   *struct {
			Data    []byte
			Version uint64
			Hash    string
			EOF     *bool
		}
	}
	bad := func() (*drive.Entry, []byte, bool, error) { return nil, nil, false, ErrUpstream }
	if err := c.request(ctx, "GET", "current?"+q.Encode(), nil, &r); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return bad()
		}
		return nil, nil, false, err
	}
	e, p := r.Entry, r.Range
	if r.Matched == nil || *r.Matched != (e != nil) || (p != nil) != (e != nil && e.Kind == "file") {
		return bad()
	}
	if e == nil {
		return nil, nil, false, nil
	}
	if e.Path != name || e.Inode != id || e.Mode > 07777 || e.Size < 0 || e.Size > drive.MaxFile || e.Links == 0 {
		return bad()
	}
	if e.Kind != "file" {
		if e.Kind != "dir" && e.Kind != "symlink" {
			return bad()
		}
		return e, nil, false, nil
	}
	if e.Mode&0400 == 0 {
		return nil, nil, false, os.ErrPermission
	}
	start := min(offset, uint64(e.Size))
	n := int(min(uint64(count), uint64(e.Size)-start))
	if p.EOF == nil || *p.EOF != (start+uint64(n) == uint64(e.Size)) || p.Version != e.Version || p.Version == 0 {
		return bad()
	}
	key, ok := keyFor(*e, int64(start), n)
	if !ok && n > 0 {
		return bad()
	}
	data := p.Data
	cached := data == nil && n > 0
	if cached {
		if prior.data == nil || prior.key != key {
			return bad()
		}
		data = prior.data
	}
	hash := sha256.Sum256(data)
	if len(data) != n || hex.EncodeToString(hash[:]) != p.Hash {
		return bad()
	}
	if cached {
		data = c.cache.hit(data)
	} else if ok {
		c.cache.mu.Lock()
		c.cache.stats.Misses++
		c.cache.mu.Unlock()
		c.cache.put(key, data)
	}
	return e, data, *p.EOF, nil
}
