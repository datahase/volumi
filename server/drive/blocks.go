package drive

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
)

// Match Darwin's observed WRITE size. Files up to one block use the
// existing single-blob representation. Lists are immutable after publication.
const blockSize = 32 << 10
const transactionBudget = 64 << 20

func (t tree) parts(e Entry) []string {
	if parts, ok := t.Blocks[e.Inode]; ok {
		return parts
	}
	return []string{e.Hash}
}

func (s *Store) fileRange(t tree, e Entry, start, end int64, staged map[string][]byte) ([]byte, error) {
	out := make([]byte, end-start)
	if start == end {
		return out, nil
	}
	parts := t.parts(e)
	width := int64(blockSize)
	if len(parts) == 1 {
		width = e.Size
	}
	for at := start; at < end; {
		idx := at / width
		if idx >= int64(len(parts)) {
			return nil, corrupt
		}
		key := parts[idx]
		data, ok := staged[key]
		if !ok {
			var err error
			data, err = s.blob(key)
			if err != nil {
				return nil, err
			}
		}
		if int64(len(data)) != min(width, e.Size-idx*width) {
			return nil, corrupt
		}
		n := copy(out[at-start:], data[at%width:])
		if n == 0 {
			return nil, corrupt
		}
		at += int64(n)
	}
	return out, nil
}

func (t *transaction) patch(n *Entry, size int64, op Operation) error {
	if size < 0 || size > MaxFile {
		return tooBig
	}
	if t.Live.Blocks == nil {
		t.Live.Blocks = make(map[uint64][]string)
	}
	next := make([]string, 0, (size+blockSize-1)/blockSize)
	old := t.Live.parts(*n)
	h := sha256.New()
	// Inspect every reused block before publishing a new receipt. Bound
	// hashing independently of staged bytes, including zero-filled holes.
	t.work += size
	if t.work > 2*MaxFile {
		return tooBig
	}
	// A sparse gap references a single deduplicated zero block.
	var zero []byte
	var zeroKey string
	for at := int64(0); at < size; at += blockSize {
		if err := t.ctx.Err(); err != nil {
			return err
		}
		end := min(size, at+blockSize)
		lo, hi := max(at, op.Offset), min(end, op.Offset+int64(len(op.Data)))
		changed := op.Kind == "write" && lo < hi
		priorEnd := min(n.Size, end)
		if !changed && end <= n.Size && end-at == min(int64(blockSize), n.Size-at) {
			key := old[at/blockSize]
			data, err := t.store.fileRange(t.Live, *n, at, end, t.blobs)
			if err != nil {
				return err
			}
			h.Write(data)
			next = append(next, key)
			continue
		}
		if !changed && at >= n.Size && end-at == blockSize {
			if zero == nil {
				zero = make([]byte, blockSize)
				zeroKey = digest(zero)
				t.blobs[zeroKey] = zero
			}
			next = append(next, zeroKey)
			h.Write(zero)
			continue
		}
		t.allocated += end - at
		if t.allocated > transactionBudget {
			return tooBig
		}
		block := make([]byte, end-at)
		if at < priorEnd && (!changed || lo > at || hi < priorEnd) {
			data, err := t.store.fileRange(t.Live, *n, at, priorEnd, t.blobs)
			if err != nil {
				return err
			}
			copy(block, data)
		}
		if changed {
			copy(block[lo-at:], op.Data[lo-op.Offset:hi-op.Offset])
		}
		h.Write(block)
		key := digest(block)
		t.blobs[key] = block
		next = append(next, key)
	}
	n.Hash = hex.EncodeToString(h.Sum(nil))
	n.Size = size
	if size == 0 {
		t.blobs[n.Hash] = []byte{}
	}
	if len(next) > 1 {
		t.Live.Blocks[n.Inode] = next
	} else {
		delete(t.Live.Blocks, n.Inode)
	}
	return nil
}

func (t *transaction) setContent(n *Entry, data []byte) error {
	t.allocated += int64(len(data))
	if t.allocated > transactionBudget {
		return tooBig
	}
	n.Hash = digest(data)
	n.Size = int64(len(data))
	delete(t.Live.Blocks, n.Inode)
	if t.Format == 1 || len(data) <= blockSize {
		t.blobs[n.Hash] = bytes.Clone(data)
		return nil
	}
	if t.Live.Blocks == nil {
		t.Live.Blocks = make(map[uint64][]string)
	}
	var keys []string
	for len(data) > 0 {
		part := data[:min(len(data), blockSize)]
		key := digest(part)
		keys = append(keys, key)
		t.blobs[key] = bytes.Clone(part)
		data = data[len(part):]
	}
	t.Live.Blocks[n.Inode] = keys
	return nil
}

// Verify the whole-file digest as well as every chunk, including ordering.
func (s *Store) checkBlocks(t tree) error {
	for id, keys := range t.Blocks {
		e := t.Nodes[id]
		if e.Kind != "file" || e.Size <= blockSize || e.Size > MaxFile || int64(len(keys)) != (e.Size+blockSize-1)/blockSize {
			return corrupt
		}
		h := sha256.New()
		for i, key := range keys {
			data, err := s.blob(key)
			if err != nil || int64(len(data)) != min(int64(blockSize), e.Size-int64(i)*blockSize) {
				return corrupt
			}
			h.Write(data)
		}
		if hex.EncodeToString(h.Sum(nil)) != e.Hash {
			return corrupt
		}
	}
	return nil
}
