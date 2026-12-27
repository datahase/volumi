package nfs3

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"hash/fnv"
	"math"
	"path"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"volumi.local/server/drive"
)

// NFS v3 procedure arguments and results only. The caller owns RPC framing,
// authentication, retransmission handling and request limits.
const (
	maxTransfer  = 1 << 20
	invalidArgs  = 22
	notSupported = 10004
)

type reader3 struct {
	b   []byte
	err uint32
}

func (r *reader3) take(n int) []byte {
	if n < 0 || n > len(r.b) {
		r.err = invalidArgs
		return nil
	}
	a := r.b[:n:n]
	r.b = r.b[n:]
	return a
}
func (r *reader3) word() uint32 {
	b := r.take(4)
	if b == nil {
		return 0
	}
	return binary.BigEndian.Uint32(b)
}
func (r *reader3) hyper() uint64 { return uint64(r.word())<<32 | uint64(r.word()) }
func (r *reader3) boolean() bool {
	v := r.word()
	if v > 1 {
		r.err = invalidArgs
	}
	return v == 1
}
func (r *reader3) opaque(limit int) []byte {
	n := int(r.word())
	if n > limit {
		r.err = invalidArgs
		return nil
	}
	data := r.take(n)
	for _, v := range r.take((-n) & 3) {
		if v != 0 {
			r.err = invalidArgs
		}
	}
	return data
}
func (r *reader3) handle() []byte {
	b := r.opaque(64)
	if len(b) == 0 {
		r.err = invalidArgs
	}
	return b
}
func (r *reader3) text(max int) string {
	v := r.opaque(max)
	if len(v) == 0 || !utf8.Valid(v) || bytes.IndexByte(v, 0) >= 0 {
		r.err = invalidArgs
	}
	return string(v)
}
func (r *reader3) name() string {
	s := r.text(255)
	if s == "." || s == ".." || strings.Contains(s, "/") {
		r.err = invalidArgs
	}
	return s
}
func (r *reader3) unsupported() {
	if r.err == 0 {
		r.err = notSupported
	}
}

func (r *reader3) attributes(q *Request, s *Service) {
	if r.boolean() {
		v := r.word()
		if v & ^uint32(0777) != 0 {
			r.unsupported()
		}
		q.Mode = &v
	}
	for i := 0; i < 2; i++ {
		if r.boolean() {
			id := r.word()
			if !s.Stable || id != []uint32{s.UID, s.GID}[i] {
				r.unsupported()
			}
		}
	}
	if r.boolean() {
		v := r.hyper()
		if q.Proc != 2 && !(q.Proc == 8 && v == 0) {
			r.unsupported()
		}
		if v > math.MaxInt64 {
			r.err = invalidArgs
		}
		q.Size = &v
	}
	for i := 0; i < 2; i++ {
		how := r.word()
		if (how == 1 || how == 2) && s.Stable && (q.Proc == 2 || q.Proc == 8 || q.Proc == 9) {
			now := time.Now().UnixNano()
			if how == 2 {
				sec, ns := r.word(), r.word()
				if ns >= 1e9 {
					r.err = invalidArgs
				}
				now = int64(sec)*1e9 + int64(ns)
			}
			if i == 0 {
				q.Atime = &now
			} else {
				q.Mtime = &now
			}
			continue
		}
		if how > 2 {
			r.err = invalidArgs
		}
		if how == 2 {
			r.word()
			if r.word() >= 1e9 {
				r.err = invalidArgs
			}
		}
		if how != 0 {
			r.unsupported()
		}
	}
}

type writer3 []byte

func (w *writer3) word(v uint32)  { *w = binary.BigEndian.AppendUint32(*w, v) }
func (w *writer3) hyper(v uint64) { *w = binary.BigEndian.AppendUint64(*w, v) }
func (w *writer3) boolean(v bool) {
	if v {
		w.word(1)
	} else {
		w.word(0)
	}
}
func (w *writer3) opaque(data []byte) {
	w.word(uint32(len(data)))
	*w = append(*w, data...)
	for len(*w)%4 != 0 {
		*w = append(*w, 0)
	}
}

func validEntry(e drive.Entry) bool {
	return e.Inode != 0 && e.Size >= 0 && (e.Kind == "file" || e.Kind == "dir" || e.Kind == "symlink")
}

func (s *Service) attrs(w *writer3, e drive.Entry) {
	typ := uint32(1)
	size := uint64(e.Size)
	if e.Kind == "dir" {
		typ = 2
	} else if e.Kind == "symlink" {
		typ = 5
		size = uint64(len(e.Target))
	}
	w.word(typ)
	w.word(e.Mode & 0777)
	w.word(uint32(e.Links))
	w.word(s.UID)
	w.word(s.GID)
	w.hyper(size)
	w.hyper(size)
	w.hyper(0)
	w.hyper(1)
	w.hyper(e.Inode)
	// Legacy entries fall back to mtime. NFSv3 timestamps
	// cannot represent dates before 1970 or after the unsigned 32-bit limit.
	ns := max(int64(0), min(e.ModifiedNs, int64(math.MaxUint32)*1e9+999999999))
	for i := 0; i < 3; i++ {
		stamp := ns
		if i == 2 && e.ChangedNs != 0 {
			stamp = max(int64(0), min(e.ChangedNs, int64(math.MaxUint32)*1e9+999999999))
		}
		if i == 0 && e.AccessedNs != nil {
			stamp = max(int64(0), min(*e.AccessedNs, int64(math.MaxUint32)*1e9+999999999))
		}
		w.word(uint32(stamp / 1e9))
		w.word(uint32(stamp % 1e9))
	}
}
func (s *Service) post(w *writer3, e drive.Entry) {
	ok := validEntry(e)
	w.boolean(ok)
	if ok {
		s.attrs(w, e)
	}
}
func (s *Service) wcc(w *writer3, e drive.Entry) {
	w.boolean(false) // No pre-op attributes supplied.
	s.post(w, e)
}

func fail3(proc, status uint32) []byte {
	var w writer3
	w.word(status)
	// Empty post-op attribute optionals and weak cache consistency records.
	count := 1
	switch proc {
	case 0, 1:
		count = 0
	case 2, 7, 8, 9, 10, 11, 12, 13, 21:
		count = 2
	case 14:
		count = 4
	case 15:
		count = 3
	}
	for i := 0; i < count; i++ {
		w.boolean(false)
	}
	return w
}

func (s *Service) Call(ctx context.Context, proc uint32, args []byte) []byte {
	if proc == 0 && len(args) == 0 {
		return nil
	}
	if proc == 0 || proc > 21 {
		return fail3(proc, notSupported)
	}
	if len(args) > maxTransfer+256 {
		return fail3(proc, invalidArgs)
	}
	r := reader3{b: args}
	q := Request{Proc: proc, Handle: r.handle()}
	var verifier []byte
	switch proc {
	case 1, 5, 18, 19, 20:
	case 2:
		r.attributes(&q, s)
		if r.boolean() {
			r.take(8)
			r.unsupported()
		}
	case 3, 12, 13:
		q.Name = r.name()
	case 4:
		q.Count = r.word()
		if q.Count&^uint32(63) != 0 {
			r.err = invalidArgs
		}
	case 6, 7, 21:
		q.Offset = r.hyper()
		q.Count = r.word()
		if q.Offset > math.MaxInt64-uint64(q.Count) || (proc != 21 && q.Count > maxTransfer) {
			r.err = invalidArgs
		}
		if proc == 7 {
			stable := r.word()
			q.Stability = stable
			q.Data = r.opaque(maxTransfer)
			if len(q.Data) != int(q.Count) || stable > 2 {
				r.err = invalidArgs
			}
			if (stable != 0 && !s.Stable) || s.Verifier == [8]byte{} {
				r.unsupported()
			}
		}
		if proc == 21 && (!s.Stable || s.Verifier == [8]byte{}) {
			r.unsupported()
		}
	case 8, 9, 10:
		q.Name = r.name()
		if proc == 8 {
			switch r.word() {
			case 0:
				r.attributes(&q, s)
				q.Unchecked = true
				if !s.Stable {
					r.unsupported()
				}
			case 1:
				r.attributes(&q, s)
			case 2:
				q.Exclusive = r.take(8)
				if !s.Stable {
					r.unsupported()
				}
			default:
				r.err = invalidArgs
			}
		} else {
			r.attributes(&q, s)
			if proc == 10 {
				q.Target = r.text(1024)
			}
		}
	case 14:
		q.Name = r.name()
		q.Other = r.handle()
		q.NewName = r.name()
	case 15:
		q.Other = r.handle()
		q.Name = r.name()
	case 16:
		q.Offset = r.hyper()
		verifier = r.take(8)
		q.Count = r.word()
		if q.Count > maxTransfer {
			q.Count = maxTransfer
		}
	default:
		return fail3(proc, notSupported)
	}
	if len(r.b) > 0 {
		r.err = invalidArgs
	}
	if r.err != 0 {
		return fail3(proc, r.err)
	}
	if ctx.Err() != nil || s.Backend == nil {
		return fail3(proc, 5)
	}
	result, status := s.Backend.Do(ctx, q)
	if proc == 7 {
		s.refused.note(q.Handle, status != 0 && status != jukebox)
	}
	if status != 0 {
		return fail3(proc, status)
	}
	if (proc == 21 || q.Stability != 0) && !result.Synced {
		return fail3(proc, 5)
	}
	e := result.Entry
	if (proc == 1 || proc == 4 || proc == 5) && !validEntry(e) {
		return fail3(proc, 5)
	}
	told := e // what the reply says about the file
	if s.refused.recent(q.Handle) || s.refused.recent(result.Handle) {
		if proc == 1 {
			return fail3(proc, jukebox)
		}
		told = drive.Entry{}
	}
	var w writer3
	w.word(0)
	switch proc {
	case 1:
		s.attrs(&w, e)
	case 21:
		s.wcc(&w, told)
		w = append(w, s.Verifier[:]...)
	case 2, 7:
		s.wcc(&w, told)
		if proc == 7 {
			w.word(q.Count)
			if result.Synced {
				w.word(2)
			} else {
				w.word(0)
			}
			w = append(w, s.Verifier[:]...)
		}
	case 3, 8, 9, 10:
		if (proc == 3 && len(result.Handle) == 0) || len(result.Handle) > 64 {
			return fail3(proc, 5)
		}
		if proc != 3 {
			w.boolean(len(result.Handle) > 0)
		}
		if len(result.Handle) > 0 {
			w.opaque(result.Handle)
		}
		s.post(&w, told)
		if proc == 3 {
			s.post(&w, result.Parent)
		} else {
			s.wcc(&w, result.Parent)
		}
	case 4:
		s.post(&w, told)
		var mask uint32
		if e.Mode&0400 != 0 {
			mask |= 1
		}
		if e.Mode&0200 != 0 {
			mask |= 4 | 8
		}
		if e.Kind == "dir" {
			if e.Mode&0100 != 0 {
				mask |= 2 | e.Mode&0200>>3 // LOOKUP, and DELETE where MODIFY holds
			} else {
				mask &^= 4 | 8
			}
		} else if e.Mode&0100 != 0 {
			mask |= 32
		}
		w.word(mask & q.Count)
	case 5:
		if e.Kind != "symlink" {
			return fail3(proc, invalidArgs)
		}
		s.post(&w, told)
		w.opaque([]byte(e.Target))
	case 6:
		if len(result.Data) > int(q.Count) {
			return fail3(proc, 5)
		}
		s.post(&w, told)
		w.word(uint32(len(result.Data)))
		w.boolean(result.EOF)
		w.opaque(result.Data)
	case 12, 13:
		s.wcc(&w, result.Parent)
	case 14:
		s.wcc(&w, result.Parent)
		s.wcc(&w, drive.Entry{})
	case 15:
		s.post(&w, told)
		s.wcc(&w, drive.Entry{})
	case 16:
		return s.directory(q, result, verifier)
	case 18:
		c := result.Capacity
		if c.Quota <= 0 || c.Used < 0 || c.Used > c.Quota {
			return fail3(proc, 5)
		}
		s.post(&w, told)
		w.hyper(uint64(c.Quota))
		w.hyper(uint64(c.Quota - c.Used))
		w.hyper(uint64(c.Quota - c.Used))
		// No independent inode capacity metric available.
		w.hyper(0)
		w.hyper(0)
		w.hyper(0)
		w.word(0)
	case 19:
		s.post(&w, told)
		for i := 0; i < 2; i++ {
			w.word(maxTransfer)
			w.word(65536)
			w.word(1)
		}
		w.word(65536)
		w.hyper(drive.MaxFile)
		w.word(0)
		w.word(1)
		w.word(1 | 2 | 8) // hard links, symlinks, homogeneous
	case 20:
		s.post(&w, told)
		w.word(32768)
		w.word(255)
		w.boolean(true)
		w.boolean(true)
		w.boolean(false)
		w.boolean(true)
	}
	return w
}

// nameCookie is a position in a listing sorted by identity. The names of one
// file share its identity, so a hash of the name takes the bits above it.
const cookieID = 54

func nameCookie(e drive.Entry) uint64 {
	h := fnv.New32a()
	h.Write([]byte(path.Base(e.Path)))
	return e.Inode | uint64(h.Sum32()&511)<<cookieID
}

func (s *Service) directory(q Request, result Result, verifier []byte) []byte {
	e := result.Entry
	if !validEntry(e) {
		e = result.Parent
	}
	h := sha256.New()
	h.Write(s.Verifier[:])
	h.Write(q.Handle)
	for _, child := range result.Entries {
		var record writer3
		record.hyper(child.Inode)
		record.hyper(child.Version)
		record.opaque([]byte(child.Path))
		h.Write(record)
	}
	cookie := h.Sum(nil)[:8]
	next := func(i int) uint64 { return uint64(i + 1) }
	if result.ByInode {
		// Positions move and versions change while a large directory is being
		// listed. Identities never return, so every cookie stays valid.
		slices.SortFunc(result.Entries, func(a, b drive.Entry) int {
			if a.Inode != b.Inode {
				return cmp.Compare(a.Inode, b.Inode)
			}
			return cmp.Compare(nameCookie(a), nameCookie(b))
		})
		// The cookie verifier must outlive this helper as well.
		sum := sha256.Sum256(q.Handle)
		cookie = sum[:8]
		next = func(i int) uint64 { return nameCookie(result.Entries[i]) }
		if after := q.Offset; after != 0 && bytes.Equal(verifier, cookie) {
			q.Offset = uint64(sort.Search(len(result.Entries), func(i int) bool {
				e := result.Entries[i]
				return e.Inode > after&(1<<cookieID-1) || e.Inode == after&(1<<cookieID-1) && nameCookie(e) > after
			}))
		} else if after != 0 {
			return fail3(16, 10003)
		}
	} else if q.Offset > uint64(len(result.Entries)) || (q.Offset != 0 && !bytes.Equal(verifier, cookie)) {
		return fail3(16, 10003)
	}
	var w writer3
	w.word(0)
	s.post(&w, e)
	w = append(w, cookie...)
	start := int(q.Offset)
	i := start
	whole, size := start, len(w) // a page ends only where its last cookie is unique
	if len(w)+8 > int(q.Count) {
		return fail3(16, 10005)
	}
	for ; i < len(result.Entries); i++ {
		child := result.Entries[i]
		name := path.Base(child.Path)
		if i == start || next(i) != next(i-1) {
			whole, size = i, len(w)
		}
		if len(w)+24+((len(name)+3)&^3)+8 > int(q.Count) {
			i, w = whole, w[:size]
			break
		}
		w.boolean(true)
		w.hyper(child.Inode)
		w.opaque([]byte(name))
		w.hyper(next(i))
	}
	if i == start && i < len(result.Entries) {
		return fail3(16, 10005)
	}
	w.boolean(false)
	w.boolean(i == len(result.Entries))
	return w
}

// ReadOnly denies modifications even if a local peer bypasses mount options.
func ReadOnly(call func(context.Context, uint32, []byte) []byte) func(context.Context, uint32, []byte) []byte {
	return func(ctx context.Context, p uint32, args []byte) []byte {
		switch p {
		case 2, 7, 8, 9, 10, 11, 12, 13, 14, 15, 21:
			return fail3(p, 30)
		}
		result := call(ctx, p, args)
		if p == 4 && len(result) >= 12 && binary.BigEndian.Uint32(result) == 0 {
			tail := result[len(result)-4:]
			binary.BigEndian.PutUint32(tail, binary.BigEndian.Uint32(tail)&^28)
		}
		return result
	}
}
