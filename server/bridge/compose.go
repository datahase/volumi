package bridge

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"

	"volumi.local/server/drive"
)

const (
	maxFrameEdits = 8
	maxFrameData  = drive.MaxRange // payload of one Save, and of one batch
	maxBatchOps   = 64             // server limit per transaction
	// The server rehashes the whole file for every patch and refuses a
	// transaction above 256 MiB of that work. Stay at half.
	maxBatchWork = 128 << 20
	maxFrameWork = 256 << 20
)

// seal binds a frame or a batch to this writer hold and to its exact bytes.
func seal(holder, domain string, m drive.Mutation) string {
	m.ID = ""
	raw, _ := json.Marshal(m)
	h := hmac.New(sha256.New, []byte(holder))
	h.Write([]byte(domain))
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil)[:16])
}
func sealFrame(holder string, m drive.Mutation) string {
	return seal(holder, "volumi-local-frame-v2", m)
}

// fileEdit is one file's part of a journal frame: an optional truncation, then
// one written range, then the final mode and mtime. It records only changed
// bytes, so recovery replays it over the server's copy.
type fileEdit struct {
	path           string
	create, unlock bool // unlock: the prior mode refuses the owner's write
	truncate       *int
	offset         int
	data           []byte
	size           int // resulting file size
	mode           uint32
	mtime          int64
	verifier       []byte // create only
}

func patchOps(ops []drive.Operation, p string, unlock bool) []drive.Operation {
	if unlock {
		writable := uint32(0600)
		ops = append(ops, drive.Operation{Kind: "setattr", Path: p, SetMode: &writable})
	}
	return ops
}
func (e fileEdit) ops() []drive.Operation {
	if e.create {
		return []drive.Operation{{Kind: "create", Path: e.path, Data: e.data, SetMode: &e.mode, SetMtime: &e.mtime, CreateVerifier: e.verifier}}
	}
	ops := patchOps(nil, e.path, e.unlock)
	if e.truncate != nil {
		ops = append(ops, drive.Operation{Kind: "truncate", Path: e.path, Size: int64(*e.truncate)})
	}
	if len(e.data) > 0 {
		// The server ignores Size on a write. It carries the work bound.
		ops = append(ops, drive.Operation{Kind: "write", Path: e.path, Offset: int64(e.offset), Data: e.data, Size: int64(e.size)})
	}
	return append(ops, drive.Operation{Kind: "setattr", Path: e.path, SetMode: &e.mode, SetMtime: &e.mtime})
}

// parseFrame authenticates one frame and returns either its single namespace
// change or its file edits. Any other shape is refused.
func parseFrame(holder string, m drive.Mutation) (*drive.Operation, []fileEdit, error) {
	if m.ID != sealFrame(holder, m) || m.ExpectedRevision == ^uint64(0) || len(m.Ops) == 0 {
		return nil, nil, ErrJournal
	}
	if op := m.Ops[0]; len(m.Ops) == 1 {
		switch op.Kind {
		case "mkdir", "rmdir", "unlink", "symlink", "rename", "link":
			return &op, nil, nil
		case "setattr":
			if op.Key == "dir" {
				return &op, nil, nil
			}
		}
	}
	var edits []fileEdit
	var again []drive.Operation
	for i := 0; i < len(m.Ops); i++ {
		op := m.Ops[i]
		e := fileEdit{path: op.Path}
		if op.Kind == "create" {
			e.create, e.data, e.size, e.verifier = true, op.Data, len(op.Data), op.CreateVerifier
		} else {
			if op.Kind == "setattr" && op.SetMtime == nil {
				e.unlock = true
				i++
			}
			if i < len(m.Ops) && m.Ops[i].Kind == "truncate" {
				n := int(m.Ops[i].Size)
				e.truncate = &n
				i++
			}
			if i < len(m.Ops) && m.Ops[i].Kind == "write" {
				e.offset, e.data, e.size = int(m.Ops[i].Offset), m.Ops[i].Data, int(m.Ops[i].Size)
				i++
			}
			if i == len(m.Ops) {
				return nil, nil, ErrJournal
			}
			op = m.Ops[i]
		}
		if op.SetMode == nil || op.SetMtime == nil || !validLocalName(e.path) || !validMode("", *op.SetMode) || e.offset < 0 ||
			e.size < 0 || e.size > maxLocalFile || e.offset > e.size-len(e.data) && len(e.data) > 0 ||
			e.truncate != nil && (*e.truncate < 0 || *e.truncate > maxLocalFile) {
			return nil, nil, ErrJournal
		}
		e.mode, e.mtime = *op.SetMode, *op.SetMtime
		for _, prior := range edits {
			if prior.path == e.path {
				return nil, nil, ErrJournal
			}
		}
		edits = append(edits, e)
		again = append(again, e.ops()...)
	}
	if len(edits) > maxFrameEdits || !reflect.DeepEqual(again, m.Ops) {
		return nil, nil, ErrJournal
	}
	return nil, edits, nil
}

// slot is one position in the composed transaction: a namespace operation, or
// everything the batch does to one file while no name could have moved.
type slot struct {
	name    *drive.Operation
	path    string
	create  bool
	unlock  bool
	patches []drive.Operation
	data    []byte // create only
	proof   []byte // create only, the exclusive verifier
	mode    uint32
	mtime   int64
}

func (s *slot) ops() []drive.Operation {
	if s.name != nil {
		return []drive.Operation{*s.name}
	}
	if s.create {
		return fileEdit{path: s.path, create: true, data: s.data, mode: s.mode, mtime: s.mtime, verifier: s.proof}.ops()
	}
	ops := patchOps(nil, s.path, s.unlock)
	if p := s.patches; len(p) == 2 && p[0].Kind == "truncate" && p[0].Size == 0 && p[1].Kind == "write" && p[1].Offset == 0 {
		ops = append(ops, drive.Operation{Kind: "replace", Path: s.path, Data: p[1].Data})
	} else {
		ops = append(ops, p...)
	}
	return append(ops, drive.Operation{Kind: "setattr", Path: s.path, SetMode: &s.mode, SetMtime: &s.mtime})
}

// splice writes data at off into buf, zero filling any gap.
func splice(buf, data []byte, off int) []byte {
	if grow := off + len(data) - len(buf); grow > 0 {
		buf = append(buf, make([]byte, grow)...)
	}
	copy(buf[off:], data)
	return buf
}

// merge folds a later edit of the same file into this slot. It reports false
// when the edit must keep its own position instead.
func (s *slot) merge(e fileEdit) bool {
	if s.create {
		if e.truncate != nil && *e.truncate > maxFrameData || len(e.data) > 0 && e.offset+len(e.data) > maxFrameData {
			return false
		}
		if e.truncate != nil {
			s.data = splice(s.data[:min(len(s.data), *e.truncate)], nil, *e.truncate)
		}
		if len(e.data) > 0 {
			s.data = splice(s.data, e.data, e.offset)
		}
	} else {
		// An earlier edit in this slot may only have changed the mode. The
		// server applies that last, so its copy can still refuse the write.
		moded := s.mode != 0 && len(s.patches) == 0 && (e.truncate != nil || len(e.data) > 0)
		s.unlock = s.unlock || e.unlock || moded
		if e.truncate != nil {
			if *e.truncate == 0 {
				s.patches = nil
			}
			s.patches = append(s.patches, drive.Operation{Kind: "truncate", Path: s.path, Size: int64(*e.truncate)})
		}
		if len(e.data) > 0 {
			next := drive.Operation{Kind: "write", Path: s.path, Offset: int64(e.offset), Data: bytes.Clone(e.data), Size: int64(e.size)}
			if n := len(s.patches); n > 0 && s.patches[n-1].Kind == "write" {
				last := &s.patches[n-1]
				at := next.Offset - last.Offset
				if at >= 0 && at <= int64(len(last.Data)) && at+int64(len(e.data)) <= maxFrameData {
					last.Data = splice(last.Data, e.data, int(at))
					last.Size = next.Size
					next.Data = nil
				}
			}
			if next.Data != nil {
				s.patches = append(s.patches, next)
			}
		}
	}
	s.mode, s.mtime = e.mode, e.mtime
	return true
}

// compose builds one server transaction from a prefix of the journal and
// returns how many frames it covers. It depends on nothing but the frames, so
// the same prefix always yields the same transaction and the same ID.
//
// Every name operation keeps its position. A later edit moves to an earlier
// position only within its own file and only while no removal, rename or link
// lies between, because any of those could change which file a path names.
func compose(holder string, remote uint64, frames []drive.Mutation) (drive.Mutation, int, error) {
	build := func(limit int) ([]drive.Operation, int, error) {
		var slots []*slot
		open := map[string]*slot{}
		var ops []drive.Operation
		for i, m := range frames[:limit] {
			name, edits, err := parseFrame(holder, m)
			if err != nil || m.ExpectedRevision != frames[0].ExpectedRevision+uint64(i) {
				return nil, 0, ErrJournal
			}
			if name != nil {
				op := *name
				op.Key = ""
				slots = append(slots, &slot{name: &op})
				switch op.Kind {
				case "unlink", "rename", "link":
					clear(open)
				}
			}
			for _, e := range edits {
				if s := open[e.path]; s != nil && !e.create && s.merge(e) {
					continue
				}
				s := &slot{path: e.path, create: e.create}
				if e.create {
					// Merges write into this copy. The frame is parsed again below.
					s.data, s.mode, s.mtime, s.proof = bytes.Clone(e.data), e.mode, e.mtime, e.verifier
				} else {
					s.merge(e)
				}
				slots = append(slots, s)
				open[e.path] = s
			}
			next, size, work := []drive.Operation{}, 0, int64(0)
			for _, s := range slots {
				for _, op := range s.ops() {
					next = append(next, op)
					size += len(op.Data)
					if op.Kind == "write" || op.Kind == "truncate" {
						work += op.Size
					}
				}
			}
			if i > 0 && (len(next) > maxBatchOps || size > maxFrameData || work > maxBatchWork) {
				return ops, i, nil
			}
			ops = next
		}
		return ops, limit, nil
	}
	ops, count, err := build(len(frames))
	if err == nil && count < len(frames) {
		// The frame that did not fit may have been folded into shared bytes.
		ops, count, err = build(count)
	}
	if err != nil || count == 0 {
		return drive.Mutation{}, 0, ErrJournal
	}
	m := drive.Mutation{ExpectedRevision: remote, Ops: ops}
	m.ID = seal(holder, "volumi-local-batch-v1", m)
	return m, count, nil
}

// expectation replays a batch's names: true means the path must exist after
// it, false that it must not. A path absent from the map is not claimed.
func expectation(ops []drive.Operation) map[string]bool {
	out := map[string]bool{}
	for _, op := range ops {
		switch op.Kind {
		case "unlink", "rmdir", "rename":
			moved := map[string]bool{}
			for p, present := range out {
				if under(p, op.Path) || op.Kind == "rename" && under(p, op.To) {
					delete(out, p)
				}
				if op.Kind == "rename" && under(p, op.Path) {
					moved[op.To+p[len(op.Path):]] = present
				}
			}
			for p, present := range moved {
				out[p] = present
			}
			out[op.Path] = false
			if op.Kind == "rename" {
				out[op.To] = true
			}
		case "link":
			out[op.To] = true
		default:
			out[op.Path] = true
		}
	}
	return out
}
