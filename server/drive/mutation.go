package drive

import (
	"context"
	"maps"
	"path"
	"strings"
	"time"
)

type transaction struct {
	ctx  context.Context
	work int64
	catalog
	blobs     map[string][]byte
	now       int64
	store     *Store
	allocated int64
}

func (s *Store) mutate(ctx context.Context, m Mutation, fingerprint string, accepted bool) (Receipt, error) {
	if !validID(m.ID) || len(m.Ops) == 0 || len(m.Ops) > 64 {
		return Receipt{}, invalid
	}
	if old, ok, err := s.receipt(m.ID); err != nil {
		return Receipt{}, err
	} else if ok {
		if old.Digest != fingerprint {
			return Receipt{}, reused
		}
		return old, nil
	}
	if m.ExpectedRevision != s.state.Revision {
		return Receipt{}, stale
	}
	purpose := s.state.Live.purpose(m.Ops)
	if !s.state.indexed() && len(s.state.Receipts) >= purpose.changes() {
		return Receipt{}, full
	}
	spare := int64(0)
	if !accepted {
		spare = s.state.spare(m.Ops)
	}
	t := transaction{ctx: ctx, catalog: s.state, blobs: map[string][]byte{}, now: time.Now().UnixNano(), store: s}
	previous := s.state.Live
	t.Previous = &previous
	// Pure data and attribute edits share the immutable path index.
	// Inserts additionally touch their parent. Other namespace edits
	// fall back to a full recount and comparison.
	namespace := false
	edits := m.Ops
	for _, op := range m.Ops {
		switch op.Kind {
		case "write", "replace", "truncate", "setattr", "chmod", "utimes", "setxattr", "removexattr":
		case "create", "mkdir", "symlink":
			namespace = true
		default:
			edits = nil // moves, links and removals need a full comparison
			namespace = true
		}
	}
	t.Live = tree{Paths: s.state.Live.Paths, Nodes: maps.Clone(s.state.Live.Nodes), Blocks: maps.Clone(s.state.Live.Blocks)}
	if namespace {
		t.Live.Paths = maps.Clone(s.state.Live.Paths)
	}
	// Keep the old map immutable until the catalog commit succeeds.
	t.Revision++
	for _, op := range m.Ops {
		if err := t.apply(op); err != nil {
			return Receipt{}, err
		}
	}
	if edits == nil {
		t.recount()
	} else if namespace {
		// Insertions only. Each new name starts with one link, plus "."
		// for a directory. Each new directory adds one link to its parent.
		// apply already stamped the affected parents at this revision.
		for _, op := range edits {
			switch op.Kind {
			case "create", "mkdir", "symlink":
				id := t.Live.Paths[op.Path]
				n := t.Live.Nodes[id]
				n.Links = 1
				if n.Kind == "dir" {
					n.Links++
					parent := t.Live.Paths[path.Dir(op.Path)]
					d := t.Live.Nodes[parent]
					d.Links++
					t.Live.Nodes[parent] = d
				}
				t.Live.Nodes[id] = n
			}
		}
	}
	used := map[string]bool{}
	if len(t.blobs) > 0 {
		mark := func(entry Entry) {
			for _, key := range t.Live.parts(entry) {
				used[key] = true
			}
		}
		if edits == nil {
			for _, entry := range t.Live.Nodes {
				mark(entry)
			}
		} else {
			for _, op := range m.Ops {
				mark(t.Live.Nodes[t.Live.Paths[op.Path]])
			}
		}
	}
	for hash := range t.blobs {
		if !used[hash] {
			delete(t.blobs, hash)
		}
	}
	result := Receipt{t.Revision, fingerprint, m.ID}
	blobs := maps.Clone(t.blobs)
	err := s.publishContext(ctx, t.catalog, t.blobs, edits, &result, purpose, spare)
	if noSpace(err) && s.state.indexed() && !s.frozen {
		if err := s.reclaim(); err != nil {
			return Receipt{}, err
		}
		err = s.publishContext(ctx, t.catalog, blobs, edits, &result, purpose, spare)
	}
	if err != nil {
		return Receipt{}, err
	}
	s.sweep(m.Ops)
	return result, nil
}

func (t *transaction) recount() {
	counts := map[uint64]int{}
	for p, id := range t.Live.Paths {
		if t.Live.Nodes[id].Kind == "dir" {
			counts[id] += 2
			if p != "/" {
				counts[t.Live.Paths[path.Dir(p)]]++
			}
		} else {
			counts[id]++
		}
	}
	for id, node := range t.Live.Nodes {
		if counts[id] == 0 {
			delete(t.Live.Nodes, id)
			delete(t.Live.Blocks, id)
			continue
		}
		if node.Links != counts[id] {
			node.Links = counts[id]
			node.Version = t.Revision
			node.ChangedNs = t.now
			t.Live.Nodes[id] = node
		}
	}
}

func (t *transaction) touchParent(p string) {
	id := t.Live.Paths[path.Dir(p)]
	parent := t.Live.Nodes[id]
	parent.Version = t.Revision
	parent.ChangedNs = t.now
	parent.ModifiedNs = t.now
	t.Live.Nodes[id] = parent
}

// The authenticated device represents the sole virtual owner. Check search
// permission from root down before disclosing or modifying a descendant.
func (t tree) parent(p string) error {
	if p == "/" {
		return nil
	}
	current := "/"
	for {
		entry, ok := t.Nodes[t.Paths[current]]
		if !ok {
			return missing
		}
		if entry.Kind != "dir" {
			return notDir
		}
		if entry.Mode&0100 == 0 {
			return denied
		}
		if current == path.Dir(p) {
			return nil
		}
		prefix := len(current)
		if current != "/" {
			prefix++
		}
		next, _, _ := strings.Cut(p[prefix:], "/")
		current = p[:prefix+len(next)]
	}
}

func (t tree) writableParent(p string) bool {
	return t.Nodes[t.Paths[path.Dir(p)]].Mode&0200 != 0
}

func (t tree) children(p string) bool {
	for key := range t.Paths {
		if strings.HasPrefix(key, p+"/") {
			return true
		}
	}
	return false
}

func (t *transaction) apply(op Operation) error {
	if len(op.CreateVerifier) != 0 && (op.Kind != "create" || len(op.CreateVerifier) != 8) {
		return invalid
	}
	if !validPath(op.Path) || op.Mode > 07777 {
		return invalid
	}
	if len(op.Data) > MaxRange {
		return tooBig
	}
	if err := t.Live.parent(op.Path); err != nil {
		return err
	}
	p := op.Path
	paths, nodes := t.Live.Paths, t.Live.Nodes
	n, found := nodes[paths[p]]
	switch op.Kind {
	case "create", "mkdir", "symlink":
		if found {
			return exists
		}
		if !t.Live.writableParent(p) {
			return denied
		}
		if len(paths) >= maxNodes {
			return full
		}
		n = Entry{Inode: t.Next, Mode: op.Mode, ChangedNs: t.now, ModifiedNs: t.now, Version: t.Revision, Xattrs: map[string][]byte{}}
		t.Next++
		switch op.Kind {
		case "create":
			n.CreateVerifier = op.CreateVerifier
			n.Kind = "file"
			if n.Mode == 0 {
				n.Mode = 0644
			}
			if err := t.setContent(&n, op.Data); err != nil {
				return err
			}
		case "mkdir":
			n.Kind = "dir"
			if n.Mode == 0 {
				n.Mode = 0755
			}
		case "symlink":
			if op.Target == "" || len(op.Target) > 4096 || strings.ContainsRune(op.Target, 0) {
				return invalid
			}
			n.Kind = "symlink"
			n.Target = op.Target
			n.Size = int64(len(op.Target))
			n.Mode = 0777
		}
		if op.SetMode != nil && n.Kind != "symlink" {
			if *op.SetMode > 0777 {
				return invalid
			}
			n.Mode = *op.SetMode
		}
		n.AccessedNs = op.AccessedNs
		if op.SetMtime != nil {
			n.ModifiedNs = *op.SetMtime
		}
		paths[p] = n.Inode
		nodes[n.Inode] = n
		t.touchParent(p)
		return nil
	}
	if !found {
		return missing
	}
	switch op.Kind {
	case "link", "rename":
		if !validPath(op.To) {
			return invalid
		}
		if p == "/" || op.To == "/" {
			return forbidden
		}
		if err := t.Live.parent(op.To); err != nil {
			return err
		}
		if !t.Live.writableParent(op.To) || (op.Kind == "rename" && !t.Live.writableParent(p)) {
			return denied
		}
		dest, ok := nodes[paths[op.To]]
		if op.Kind == "link" {
			if ok {
				return exists
			}
			if n.Kind != "file" {
				return forbidden
			}
			if len(paths) >= maxNodes {
				return full
			}
			paths[op.To] = n.Inode
			t.touchParent(op.To)
			return nil
		}
		if ok && op.fresh {
			return exists
		}
		if ok && n.Inode == dest.Inode {
			return nil
		}
		if n.Kind == "dir" && strings.HasPrefix(op.To, p+"/") {
			return invalid
		}
		if ok {
			if n.Kind == "dir" && dest.Kind != "dir" {
				return notDir
			}
			if n.Kind != "dir" && dest.Kind == "dir" {
				return isDir
			}
			if dest.Kind == "dir" && t.Live.children(op.To) {
				return nonempty
			}
		}
		if !canMoveLink(n, p, op.To) {
			return denied
		}
		if n.Kind == "dir" {
			moved := map[string]uint64{}
			for key, id := range paths {
				if strings.HasPrefix(key, p+"/") {
					next := op.To + key[len(p):]
					if len(next) > 4096 {
						return invalid
					}
					if !canMoveLink(nodes[id], key, next) {
						return denied
					}
					moved[next] = id
				}
			}
			for next := range moved {
				delete(paths, p+next[len(op.To):])
			}
			maps.Copy(paths, moved)
		}
		n.ChangedNs = t.now
		nodes[n.Inode] = n
		delete(paths, p)
		paths[op.To] = n.Inode
		t.touchParent(p)
		t.touchParent(op.To)
		return nil
	case "unlink", "rmdir":
		if p == "/" {
			return forbidden
		}
		if !t.Live.writableParent(p) {
			return denied
		}
		if op.Kind == "unlink" && n.Kind == "dir" {
			return isDir
		}
		if op.Kind == "rmdir" && n.Kind != "dir" {
			return notDir
		}
		if n.Kind == "dir" && t.Live.children(p) {
			return nonempty
		}
		delete(paths, p)
		t.touchParent(p)
		return nil
	case "write", "replace", "truncate":
		if n.Kind == "dir" {
			return isDir
		}
		if n.Kind != "file" {
			return invalid
		}
		if n.Mode&0200 == 0 {
			return denied
		}
		if op.Kind == "replace" {
			if err := t.setContent(&n, op.Data); err != nil {
				return err
			}
		} else {
			if op.Offset < 0 || op.Size < 0 {
				return invalid
			}
			if op.Offset > MaxFile-int64(len(op.Data)) || op.Size > MaxFile {
				return tooBig
			}
			if op.Kind == "write" && len(op.Data) == 0 {
				return nil
			}
			size := op.Size
			if op.Kind == "write" {
				size = max(n.Size, op.Offset+int64(len(op.Data)))
			}
			if t.Format >= 2 {
				if err := t.patch(&n, size, op); err != nil {
					return err
				}
			} else {
				if size > transactionBudget-t.allocated {
					return tooBig
				}
				old, ok := t.blobs[n.Hash]
				if !ok {
					var err error
					old, err = t.store.blob(n.Hash)
					if err != nil {
						return err
					}
				}
				data := make([]byte, size)
				copy(data, old)
				if op.Kind == "write" {
					copy(data[op.Offset:], op.Data)
				}
				if err := t.setContent(&n, data); err != nil {
					return err
				}
			}
		}
		n.ModifiedNs = t.now
		// Apply combined SETATTR only after truncate checked the old permissions.
		if op.Kind != "truncate" {
			break
		}
		fallthrough
	case "setattr":
		if op.SetMode != nil {
			if *op.SetMode > 0777 {
				return invalid
			}
			n.Mode = *op.SetMode
		}
		if op.AccessedNs != nil {
			n.AccessedNs = op.AccessedNs
		}
		if op.SetMtime != nil {
			n.ModifiedNs = *op.SetMtime
		}
	case "chmod":
		n.Mode = op.Mode
	case "utimes":
		n.ModifiedNs = op.ModifiedNs
	case "setxattr", "removexattr":
		if n.Mode&0200 == 0 {
			return denied
		}
		if op.Key == "" || len(op.Key) > 255 || strings.ContainsRune(op.Key, 0) || len(op.Data) > 65536 {
			return invalid
		}
		n.Xattrs = maps.Clone(n.Xattrs)
		if op.Kind == "setxattr" {
			n.Xattrs[op.Key] = append([]byte{}, op.Data...)
			if len(n.Xattrs) > 64 {
				return full
			}
		} else {
			if _, ok := n.Xattrs[op.Key]; !ok {
				return problem("ENOATTR")
			}
			delete(n.Xattrs, op.Key)
		}
	default:
		return invalid
	}
	n.ChangedNs = t.now
	n.Version = t.Revision
	nodes[n.Inode] = n
	return nil
}
