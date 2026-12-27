package drive

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"
)

// One canonical delta and receipt per frame. The caller must verify Parent
// against the trusted predecessor, require the next revision, and validate
// the expanded tree and its referenced blobs before accepting the revision.
// Checksums detect damage. They cannot authenticate an untrusted writer or
// establish whether a valid prefix lost a later complete frame.
type logRecord struct {
	Revision uint64
	Next     uint64
	Receipt  Receipt
	Delta    tree
	Parent   string
	Inline   map[string][]byte `json:"inline,omitempty"`
}

const (
	maxInlineItems     = 64
	maxInlineBytes     = 64 << 10
	maxInlineItemBytes = 32 << 10
	logFrameMagic      = "VOLLOG01"
	logFrameEnd        = "ENDLOG01"
	logFrameHeader     = len(logFrameMagic) + 8 // big-endian length and complement
	logFrameOverhead   = logFrameHeader + sha256.Size + len(logFrameEnd)
)

// Validate structural invariants independent of the base. Bound the total
// variable-size fields before asking encoding/json to allocate for them.
func (r logRecord) check() error {
	if r.Revision == 0 || r.Revision > maxReceipts || r.Next < 3 || r.Receipt.Revision != r.Revision ||
		!validID(r.Receipt.ID) || !validHash(r.Receipt.Digest) || !validHash(r.Parent) {
		return corrupt
	}
	d := r.Delta
	if d.Nodes == nil || d.Paths == nil || len(d.Nodes) > 2*maxNodes || len(d.Paths) > 2*maxNodes || len(d.Blocks) > maxNodes {
		return corrupt
	}
	budget := maxCatalog
	for p, id := range d.Paths {
		if !validPath(p) || id == 1 || id >= r.Next || p == "/" && id != 2 || p != "/" && id == 2 {
			return corrupt
		}
		budget -= len(p)
		if budget < 0 {
			return full
		}
	}
	for id, e := range d.Nodes {
		if id < 2 || id >= r.Next {
			return corrupt
		}
		if e.Inode == 0 {
			if id == 2 || !reflect.DeepEqual(e, Entry{}) {
				return corrupt
			}
			continue
		}
		if e.Inode != id || e.Path != "" || e.Version > r.Revision || e.Mode > 07777 || e.Links <= 0 || e.Links > maxNodes+1 || e.Xattrs == nil || len(e.Xattrs) > 64 || id == 2 && e.Kind != "dir" {
			return corrupt
		}
		if len(e.CreateVerifier) != 0 && (e.Kind != "file" || len(e.CreateVerifier) != 8) {
			return corrupt
		}
		switch e.Kind {
		case "file":
			if e.Size < 0 || e.Size > MaxFile || !validHash(e.Hash) || e.Target != "" || e.Size > blockSize && len(d.Blocks[id]) == 0 {
				return corrupt
			}
		case "dir":
			if e.Target != "" || e.Hash != "" || e.Size != 0 {
				return corrupt
			}
		case "symlink":
			if len(e.Target) == 0 || len(e.Target) > 4096 || int64(len(e.Target)) != e.Size || e.Hash != "" || !utf8.ValidString(e.Target) || strings.ContainsRune(e.Target, 0) {
				return corrupt
			}
		default:
			return corrupt
		}
		budget -= len(e.Target)
		for k, v := range e.Xattrs {
			if len(k) == 0 || len(k) > 255 || !utf8.ValidString(k) || strings.ContainsRune(k, 0) || len(v) > 65536 {
				return corrupt
			}
			budget -= len(k) + len(v)
			if budget < 0 {
				return full
			}
		}
		if budget < 0 {
			return full
		}
	}
	for id, keys := range d.Blocks {
		e := d.Nodes[id]
		if e.Kind != "file" || e.Size <= blockSize || int64(len(keys)) != (e.Size+blockSize-1)/blockSize {
			return corrupt
		}
		budget -= 64 * len(keys)
		if budget < 0 {
			return full
		}
		for _, key := range keys {
			if !validHash(key) {
				return corrupt
			}
		}
	}
	if len(r.Inline) == 0 {
		return nil
	}
	if len(r.Inline) > maxInlineItems {
		return corrupt
	}
	left := maxInlineBytes
	for key, data := range r.Inline {
		if data == nil || len(data) > maxInlineItemBytes || len(data) > left || !validHash(key) || digest(data) != key {
			return corrupt
		}
		left -= len(data)
	}
	// The delta must account for every packed object. Check each use,
	// including duplicate references and the final partial file block.
	used := make(map[string]bool, len(r.Inline))
	for _, e := range d.Nodes {
		if e.Kind != "file" {
			continue
		}
		for i, key := range d.parts(e) {
			if data, ok := r.Inline[key]; ok {
				if int64(len(data)) != min(int64(blockSize), e.Size-int64(i)*blockSize) {
					return corrupt
				}
				used[key] = true
			}
		}
	}
	if len(used) != len(r.Inline) {
		return corrupt
	}
	return nil
}

func encodeLogRecord(r logRecord) ([]byte, string, error) {
	if err := r.check(); err != nil {
		return nil, "", err
	}
	body, err := json.Marshal(r)
	if err != nil {
		return nil, "", err
	}
	if len(body) > maxCatalog {
		return nil, "", full
	}
	raw := frameLogBody(body)
	return raw, digest(raw), nil
}

func frameLogBody(body []byte) []byte {
	buf := make([]byte, logFrameOverhead+len(body))
	copy(buf, logFrameMagic)
	n := uint32(len(body))
	binary.BigEndian.PutUint32(buf[len(logFrameMagic):], n)
	binary.BigEndian.PutUint32(buf[len(logFrameMagic)+4:], ^n)
	end := logFrameHeader + copy(buf[logFrameHeader:], body)
	hash := sha256.Sum256(buf[:end])
	copy(buf[end:], hash[:])
	copy(buf[end+sha256.Size:], logFrameEnd)
	return buf
}

// Read exactly one frame without consuming any of its successor. EOF is
// clean only at the frame boundary. All other errors return a zero record,
// no hash, and the count consumed, never permission to truncate the stream.
func readLogRecord(reader io.Reader) (logRecord, string, int64, error) {
	var header [logFrameHeader]byte
	n, err := readLogPart(reader, header[:])
	if err != nil {
		return logRecord{}, "", int64(n), err
	}
	length := binary.BigEndian.Uint32(header[len(logFrameMagic):])
	if string(header[:len(logFrameMagic)]) != logFrameMagic || length == 0 || length > maxCatalog || binary.BigEndian.Uint32(header[len(logFrameMagic)+4:]) != ^length {
		return logRecord{}, "", int64(n), corrupt
	}
	raw := make([]byte, logFrameOverhead+int(length))
	copy(raw, header[:])
	m, err := readLogPart(reader, raw[logFrameHeader:])
	size := int64(n + m)
	if err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return logRecord{}, "", size, err
	}
	end := logFrameHeader + int(length)
	sum := sha256.Sum256(raw[:end])
	if !bytes.Equal(sum[:], raw[end:end+sha256.Size]) || string(raw[end+sha256.Size:]) != logFrameEnd {
		return logRecord{}, "", size, corrupt
	}
	var r logRecord
	body := raw[logFrameHeader:end]
	if json.Unmarshal(body, &r) != nil || r.check() != nil {
		return logRecord{}, "", size, corrupt
	}
	// Exact re-encoding also rejects duplicate or unknown keys, alternate
	// number spellings, invalid UTF-8 substitution and noncanonical spacing.
	canonical, err := json.Marshal(r)
	if err != nil || !bytes.Equal(canonical, body) {
		return logRecord{}, "", size, corrupt
	}
	return r, digest(raw), size, nil
}

// Preserve a backing-store error accompanying the final bytes, unlike
// io.ReadFull which suppresses it if the requested buffer was filled.
func readLogPart(r io.Reader, b []byte) (int, error) {
	off := 0
	for off < len(b) {
		n, err := r.Read(b[off:])
		if n < 0 || n > len(b)-off {
			return off, corrupt
		}
		off += n
		if err == io.EOF {
			if off == len(b) {
				return off, nil
			}
			if off != 0 {
				return off, io.ErrUnexpectedEOF
			}
		}
		if err != nil {
			return off, err
		}
		if n == 0 {
			return off, io.ErrNoProgress
		}
	}
	return off, nil
}
