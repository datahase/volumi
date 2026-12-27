package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"

	"volumi.local/server/drive"
)

// chunkSize is the unit that is kept, evicted and fetched. A file far larger
// than memory therefore never has to be resident as a whole.
var ( // tests use tiny chunks
	chunkSize = 1 << 20
	zeroFill  = 4 << 20 // a larger hole stays cold instead of taking memory
)

// chunk is one part of a file. It is cold when data is nil: its bytes are the
// server's copy once every change up to gen has arrived there.
type chunk struct {
	data []byte
	gen  uint64 // generation of the last change
	sum  string // digest of the evicted bytes
}

// patch is a range written into a cold chunk. Its bytes exist only in the
// journal, so its digest is kept until the server's copy was compared.
type patch struct {
	off, size int
	sum       string
}

func chunkCount(size int) int { return (max(size, 0) + chunkSize - 1) / chunkSize }

func (n *localNode) chunkLen(i int) int { return min(chunkSize, n.size-i*chunkSize) }

// covers reports whether [off, end) can be read here.
func (n *localNode) covers(off, end int) bool {
	if n.size < 0 {
		return false
	}
	if off >= end {
		return true // nothing to cover, whatever chunk it lies in
	}
	for i := off / chunkSize; i*chunkSize < min(end, n.size); i++ {
		if n.chunks[i].data == nil {
			return false
		}
	}
	return true
}
func (n *localNode) resident() bool { return n.covers(0, n.size) }

// content requires a covered range. Within one chunk it does not copy.
func (n *localNode) content(off, end int) []byte {
	if off >= end {
		return nil
	}
	if i := off / chunkSize; (end-1)/chunkSize == i {
		at := i * chunkSize
		return n.chunks[i].data[off-at : end-at : end-at]
	}
	out := make([]byte, 0, end-off)
	for off < end {
		at := off / chunkSize * chunkSize
		stop := min(end, at+chunkSize)
		out = append(out, n.chunks[at/chunkSize].data[off-at:stop-at]...)
		off = stop
	}
	return out
}

func (w *WorkingSet) put(c *chunk, data []byte, gen uint64) {
	w.hot += len(data) - len(c.data)
	c.data, c.gen, c.sum = data, gen, ""
}

// release forgets a file's resident bytes, for a file without names.
func (w *WorkingSet) release(n *localNode) {
	for i := range n.chunks {
		w.hot -= len(n.chunks[i].data)
	}
	n.chunks = nil
}

// setCold describes a file that exists only on the server so far.
func (n *localNode) setCold(size int, gen uint64) {
	n.size, n.chunks = size, make([]chunk, chunkCount(size))
	for i := range n.chunks {
		n.chunks[i].gen = gen
	}
}

func (w *WorkingSet) resize(n *localNode, size int, gen uint64) {
	old := n.size
	if old < 0 { // offline inspection learns the size from the journal
		n.setCold(size, gen)
		return
	}
	if size == old {
		return
	}
	n.size = size
	count := chunkCount(size)
	for i := count; i < len(n.chunks); i++ {
		w.hot -= len(n.chunks[i].data)
	}
	n.chunks = n.chunks[:min(count, len(n.chunks))]
	// The chunk that held the old or new end changes its length.
	if i := min(old, size) / chunkSize; i < len(n.chunks) {
		c := &n.chunks[i]
		if c.data == nil {
			c.gen, c.sum = gen, ""
		} else if have := len(c.data); have != n.chunkLen(i) {
			next := make([]byte, n.chunkLen(i))
			copy(next, c.data)
			w.put(c, next, gen)
		}
	}
	for i := len(n.chunks); i < count; i++ {
		n.chunks = append(n.chunks, chunk{gen: gen})
		if size-old <= zeroFill {
			w.put(&n.chunks[i], make([]byte, n.chunkLen(i)), gen)
		}
	}
	keep := n.owed[:0]
	for _, p := range n.owed {
		if p.off+p.size <= size {
			keep = append(keep, p)
		}
	}
	n.owed = keep
}

// splice applies one written range. It never needs the bytes around it: a
// partly written cold chunk stays cold, with the journal holding the patch and
// the server the base. Requiring the base here once stalled a mount forever.
func (w *WorkingSet) splice(n *localNode, off int, data []byte, gen uint64) {
	end := off + len(data)
	fresh := chunkCount(n.size) // chunks from here on have no older bytes
	if end > n.size {
		w.resize(n, end, gen)
	}
	// shortcut: a partly overwritten patch loses its whole digest, so the rest of
	// it is not read back. Split patches if the server ever corrupts a range.
	keep := n.owed[:0]
	for _, p := range n.owed {
		if p.off+p.size <= off || p.off >= end {
			keep = append(keep, p)
		}
	}
	n.owed = keep
	for i := off / chunkSize; i*chunkSize < end; i++ {
		at, c := i*chunkSize, &n.chunks[i]
		lo, hi := max(off, at), min(end, at+chunkSize)
		size := n.chunkLen(i)
		if c.data == nil && hi-lo < size && i < fresh {
			c.gen, c.sum = gen, ""
			n.owed = append(n.owed, patch{lo, hi - lo, hashOf(data[lo-off : hi-off])})
			continue
		}
		next := make([]byte, size) // never edit bytes a reader may hold
		copy(next, c.data)
		copy(next[lo-at:], data[lo-off:hi-off])
		w.put(c, next, gen)
	}
}

// cost bounds the memory an edit may add.
func (n *localNode) cost(truncate *int, size, off, length int) int {
	total, base := 0, max(n.size, 0)
	grow := func(to int) {
		if to > base && to-base <= zeroFill {
			total += to - base
		} else if to > base && base%chunkSize != 0 {
			total += chunkSize - base%chunkSize // the old last chunk is filled up
		}
		base = to
	}
	if truncate != nil {
		grow(*truncate)
	}
	grow(size)
	if length > 0 {
		total += min((off+length-1)/chunkSize*chunkSize+chunkSize, size) - off/chunkSize*chunkSize
	}
	return total
}

// room evicts chunks that the server already holds. Names and digests stay.
// A chunk of a file that was renamed or changed since cannot be read back until
// that change arrives, so those go second. Keeping them would stall an
// installer that renames every package at the end until its whole backlog had
// drained. Files being edited go last.
func (w *WorkingSet) room(needed int, keep ...*localNode) bool {
	for pass := 0; pass < 3 && w.hot+needed > maxLocalHot; pass++ {
		w.evict(needed, pass, keep)
	}
	return w.hot+needed <= maxLocalHot
}
func (w *WorkingSet) evict(needed, pass int, keep []*localNode) {
	for _, n := range w.nodes {
		if len(n.chunks) == 0 || pass == 0 && w.pinned(n) > w.verified || pass < 2 && contains(keep, n) {
			continue
		}
		for i := range n.chunks {
			c := &n.chunks[i]
			if c.data == nil || c.gen > w.verified {
				continue
			}
			c.sum = hashOf(c.data)
			if len(n.chunks) == 1 && n.hash == "" {
				n.hash = c.sum // confirm still compares it once the name arrives
			}
			w.hot -= len(c.data)
			c.data = nil
			// Free a quarter at once, so that a scan is rare.
			if w.hot+needed <= maxLocalHot*3/4 {
				return
			}
		}
	}
}
func contains(list []*localNode, n *localNode) bool {
	for _, k := range list {
		if k == n {
			return true
		}
	}
	return false
}

func hashOf(data ...[]byte) string {
	h := sha256.New()
	for _, d := range data {
		h.Write(d)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// evidence is what one file must equal on the server: the digest of the whole
// file when all of it is known here, or else every range changed since the last
// comparison. Bytes are shared, not copied, so digests are taken unlocked.
type evidence struct {
	n      *localNode
	e      drive.Entry
	whole  [][]byte
	ranges []patch
	parts  [][]byte // parallel to ranges, nil when the digest is known
}

func (n *localNode) evidence(e drive.Entry) evidence {
	v := evidence{n: n, e: e}
	if n.hash != "" {
		return v // already compared with the listing
	}
	if n.resident() {
		v.whole = make([][]byte, 0, len(n.chunks))
		for _, c := range n.chunks {
			v.whole = append(v.whole, c.data)
		}
		return v
	}
	for _, p := range n.owed {
		v.ranges, v.parts = append(v.ranges, p), append(v.parts, nil)
	}
	for i, c := range n.chunks {
		if c.gen > n.checked && (c.data != nil || c.sum != "") {
			v.ranges, v.parts = append(v.ranges, patch{i * chunkSize, n.chunkLen(i), c.sum}), append(v.parts, c.data)
		}
	}
	return v
}

func (c *Client) compare(ctx context.Context, v evidence) error {
	if v.whole != nil && hashOf(v.whole...) != v.e.Hash {
		return ErrUpstream
	}
	for i, p := range v.ranges {
		got, err := c.readRemote(ctx, v.e, int64(p.off), p.size)
		if err != nil {
			return err
		}
		if v.parts[i] != nil && !bytes.Equal(got, v.parts[i]) || v.parts[i] == nil && hashOf(got) != p.sum {
			return ErrUpstream
		}
	}
	return nil
}
