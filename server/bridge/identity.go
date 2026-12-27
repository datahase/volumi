package bridge

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path"

	"volumi.local/server/drive"
)

// File identities must survive a helper restart, or the kernel's open handles
// go stale and its unwritten pages are lost. A new file's identity follows from
// its journal generation, so a replay assigns it again. Before the journal
// releases a creation, a synced record ties that identity to the server's
// inode. Everything else is known only by the server's inode.
//
// All identities stay below 2^53, which programs using floating point need.
const (
	perFrame   = 4 // bits, above maxFrameEdits
	byInode    = 1 << 52
	imagined   = 1 << 48 // offline inspection only
	recordSize = 20
	maxNames   = 131072 // the server's limit when it reports none is lower
)

func (w *WorkingSet) newID(gen uint64) uint64 {
	if gen == imagined { // unbounded there, never served, never reused
		w.idImagined++
		return byInode<<1 | w.idImagined
	}
	if gen != w.idGen {
		w.idGen, w.idNext = gen, 0
	}
	id := gen<<perFrame | w.idNext
	w.idNext++
	return id
}

// births follows the names a run of frames created and reports where each new
// identity ends up. It must number creations exactly as newID does.
func births(frames []drive.Mutation) map[string]uint64 {
	out := map[string]uint64{}
	for _, m := range frames {
		id := (m.ExpectedRevision + 1) << perFrame
		for _, op := range m.Ops {
			switch op.Kind {
			case "create", "mkdir", "symlink":
				out[op.Path] = id
				id++
			case "link":
				if from, ok := out[op.Path]; ok {
					out[op.To] = from
				}
			case "unlink", "rmdir":
				delete(out, op.Path)
			case "rename":
				moved := map[string]uint64{}
				for p, id := range out {
					if under(p, op.Path) {
						moved[op.To+p[len(op.Path):]] = id
						delete(out, p)
					} else if under(p, op.To) {
						delete(out, p)
					}
				}
				for p, id := range moved {
					out[p] = id
				}
			}
		}
	}
	return out
}

type identity struct{ inode, id uint64 }

// identities is an append-only file of fixed records. A torn tail is dropped:
// the creations it described are still in the journal.
type identities struct {
	f    *os.File
	end  int64
	byID map[uint64]uint64
}

func (r identity) encode() []byte {
	b := binary.BigEndian.AppendUint64(nil, r.inode)
	b = binary.BigEndian.AppendUint64(b, r.id)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(b))
}

func openIdentities(name string, fresh bool) (*identities, error) {
	if info, err := os.Lstat(name); err == nil && !info.Mode().IsRegular() {
		return nil, ErrJournal
	}
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(name)
	if err != nil || fresh && len(raw) != 0 {
		return nil, errors.Join(ErrJournal, err, f.Close())
	}
	t := &identities{f: f, byID: map[uint64]uint64{}}
	for ; len(raw) >= recordSize; raw = raw[recordSize:] {
		r := identity{binary.BigEndian.Uint64(raw), binary.BigEndian.Uint64(raw[8:])}
		if string(r.encode()) != string(raw[:recordSize]) || r.id >= byInode {
			break
		}
		t.byID[r.inode] = r.id
		t.end += recordSize
	}
	dir, err := os.Open(path.Dir(name))
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	defer dir.Close()
	if err = errors.Join(f.Truncate(t.end), f.Sync(), dir.Sync()); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return t, nil
}

func (t *identities) lookup(inode uint64) uint64 {
	if id, ok := t.byID[inode]; ok {
		return id
	}
	return byInode | inode
}

// add returns once the records are durable. The publisher is the only caller.
// shortcut: 20 bytes per file ever created here, compact it when that matters.
func (t *identities) add(list []identity) error {
	var raw []byte
	for _, r := range list {
		if old, ok := t.byID[r.inode]; ok {
			if old != r.id {
				return ErrJournal
			}
			continue
		}
		raw = append(raw, r.encode()...)
	}
	if len(raw) == 0 {
		return nil
	}
	if _, err := t.f.WriteAt(raw, t.end); err != nil {
		return err
	}
	if err := t.f.Sync(); err != nil {
		return err
	}
	t.end += int64(len(raw))
	for _, r := range list {
		t.byID[r.inode] = r.id
	}
	return nil
}
func (t *identities) close() error {
	if t == nil {
		return nil
	}
	return t.f.Close()
}
