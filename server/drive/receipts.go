package drive

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
)

// The receipt map remains authoritative. Keep the canonical, sorted JSON
// members for serialization under the same Store lock. At most maxReceipts
// entries, no more than maxCatalog encoded bytes. Rebuild on every open.
type receiptMember struct {
	id  string
	raw []byte
}

type receiptIndex struct {
	members []receiptMember
	size    int
}

func member(r Receipt) (receiptMember, error) {
	if !validID(r.ID) || !validHash(r.Digest) {
		return receiptMember{}, corrupt
	}
	data, err := json.Marshal(map[string]Receipt{r.ID: r})
	if err != nil {
		return receiptMember{}, err
	}
	return receiptMember{r.ID, data[1 : len(data)-1]}, nil
}

func (idx *receiptIndex) rebuild(receipts map[string]Receipt) error {
	ids := slices.Sorted(maps.Keys(receipts))
	for _, id := range ids {
		entry, err := member(receipts[id])
		if err != nil {
			return err
		}
		idx.add(len(idx.members), entry)
	}
	return nil
}

func (idx *receiptIndex) add(pos int, entry receiptMember) {
	idx.members = slices.Insert(idx.members, pos, entry)
	idx.size += len(entry.raw) + 1
}

// Encode the same catalog envelope as encodeCatalog. The new receipt is
// streamed at its sorted position, without mutating either index on failure.
func (idx *receiptIndex) encode(c catalog, pos int, entry receiptMember) ([]byte, error) {
	return idx.encodeInto(c, pos, entry, nil)
}

func (idx *receiptIndex) encodeInto(c catalog, pos int, entry receiptMember, scratch []byte) ([]byte, error) {
	if pos < 0 || pos > len(idx.members) || len(idx.members) >= maxReceipts ||
		len(idx.members) != len(c.Receipts) || uint64(len(idx.members)+1) != c.Revision {
		return nil, corrupt
	}
	c.Receipts = nil
	prefix, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	if !bytes.HasSuffix(prefix, []byte(`"Receipts":null}`)) {
		return nil, corrupt
	}
	prefix = prefix[:len(prefix)-len("null}")]
	capacity := len(prefix) + idx.size + len(entry.raw) + 96
	if capacity > maxCatalog+96 {
		return nil, full
	}
	raw := scratch[:0]
	if cap(raw) < capacity {
		// Round up gradually for a growing catalog, bounded by the wire limit.
		raw = make([]byte, 0, min(maxCatalog+96, capacity+capacity/8))
	}
	raw = append(raw, `{"State":`...)
	start := len(raw)
	raw = append(raw, prefix...)
	raw = append(raw, '{')
	for _, m := range idx.members[:pos] {
		raw = append(raw, m.raw...)
		raw = append(raw, ',')
	}
	raw = append(raw, entry.raw...)
	for _, m := range idx.members[pos:] {
		raw = append(raw, ',')
		raw = append(raw, m.raw...)
	}
	raw = append(raw, '}', '}')
	sum := digest(raw[start:])
	raw = append(raw, `,"SHA256":"`...)
	raw = append(raw, sum...)
	return append(raw, `"}`...), nil
}
