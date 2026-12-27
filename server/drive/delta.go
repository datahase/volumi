package drive

import (
	"encoding/json"
	"maps"
	"path"
)

// Large catalogs store a single immutable tree and two independently
// reconstructible overlays. Never chain snapshots. The commit point remains
// the checksummed catalog rename, after the base and data are synced.
const baseStride = 1024

func difference(base, current tree) tree {
	d := tree{Paths: map[string]uint64{}, Nodes: map[uint64]Entry{}, Blocks: map[uint64][]string{}}
	for name, id := range current.Paths {
		if base.Paths[name] != id {
			d.Paths[name] = id
		}
	}
	for name := range base.Paths {
		if _, ok := current.Paths[name]; !ok {
			d.Paths[name] = 0
		}
	}
	for id, e := range current.Nodes {
		// Every modified inode has a new version. Include the status-change
		// timestamp for renames that retain the same content version.
		prior, ok := base.Nodes[id]
		if ok && e.Version == prior.Version && e.ChangedNs == prior.ChangedNs {
			continue
		}
		d.Nodes[id] = e
		if parts, ok := current.Blocks[id]; ok {
			d.Blocks[id] = parts
		}
	}
	for id := range base.Nodes {
		if _, ok := current.Nodes[id]; !ok {
			d.Nodes[id] = Entry{}
		}
	}
	return d
}

func expand(base, d tree) (tree, error) {
	if d.Nodes == nil || d.Paths == nil {
		return tree{}, corrupt
	}
	t := tree{Paths: maps.Clone(base.Paths), Nodes: maps.Clone(base.Nodes), Blocks: maps.Clone(base.Blocks)}
	if t.Blocks == nil {
		t.Blocks = make(map[uint64][]string)
	}
	for name, id := range d.Paths {
		if id == 0 {
			delete(t.Paths, name)
		} else {
			t.Paths[name] = id
		}
	}
	for id, e := range d.Nodes {
		delete(t.Blocks, id)
		if e.Inode == 0 {
			delete(t.Nodes, id)
		} else if id == e.Inode {
			t.Nodes[id] = e
		} else {
			return tree{}, corrupt
		}
	}
	for id, keys := range d.Blocks {
		if d.Nodes[id].Kind != "file" {
			return tree{}, corrupt
		}
		t.Blocks[id] = keys
	}
	return t, nil
}

func (s *Store) expandCatalog() error {
	c := &s.state
	if !c.delta() {
		if c.Base != "" {
			return corrupt
		}
		return nil
	}
	if !validHash(c.Base) || c.Previous == nil {
		return corrupt
	}
	raw, err := s.blob(c.Base)
	if err != nil || len(raw) > maxCatalog {
		return corrupt
	}
	var base tree
	if json.Unmarshal(raw, &base) != nil || base.Nodes == nil || base.Paths == nil || len(base.Nodes) > maxNodes || len(base.Paths) > maxNodes {
		return corrupt
	}
	s.base = &base
	s.baseSize = int64(len(raw))
	c.Live, err = expand(base, c.Live)
	if err != nil {
		return err
	}
	previous, err := expand(base, *c.Previous)
	if err != nil {
		return err
	}
	c.Previous = &previous
	live := difference(base, c.Live)
	s.liveDelta = &live
	return nil
}

func compactCatalog(c catalog, base *tree) ([]byte, error) {
	if c.paged() {
		tail, err := c.verifiedTail()
		if err != nil {
			return nil, err
		}
		c.Receipts = tail
	}
	if c.delta() {
		if base == nil || c.Previous == nil {
			return nil, corrupt
		}
		c.Live = difference(*base, c.Live)
		previous := difference(*base, *c.Previous)
		c.Previous = &previous
	}
	return encodeCatalog(c)
}

// Previous always equals the last committed live tree. A change of baseline
// invalidates both overlays. Never update the cached overlay on a failed publish.
func (s *Store) encodePublication(c catalog, base *tree, edits []Operation) ([]byte, *tree, error) {
	return s.encodeWith(c, base, edits, encodeCatalog)
}

func (s *Store) encodeWith(c catalog, base *tree, edits []Operation, encode func(catalog) ([]byte, error)) ([]byte, *tree, error) {
	if !c.delta() {
		raw, err := encode(c)
		return raw, nil, err
	}
	if base == nil || c.Previous == nil {
		return nil, nil, corrupt
	}
	var live tree
	if base != s.base || s.liveDelta == nil {
		old := difference(*base, *c.Previous)
		c.Previous = &old
		live = difference(*base, c.Live)
	} else {
		c.Previous = s.liveDelta
		if len(edits) == 0 {
			live = difference(*base, c.Live)
		} else {
			live = updateDelta(*s.liveDelta, *base, c.Live, edits)
		}
	}
	c.Live = live
	raw, err := encode(c)
	return raw, &live, err
}

// Only content, attribute and insertion operations reach this path. Inserts
// can reuse names previously removed from the baseline, but never inode IDs.
func updateDelta(prior, base, current tree, edits []Operation) tree {
	d := tree{Paths: prior.Paths, Nodes: maps.Clone(prior.Nodes), Blocks: maps.Clone(prior.Blocks)}
	pathsCopied := false
	note := func(name string) {
		id := current.Paths[name]
		e := current.Nodes[id]
		orig, found := base.Nodes[id]
		if found && orig.Version == e.Version && orig.ChangedNs == e.ChangedNs {
			return
		}
		d.Nodes[id] = e
		if parts, ok := current.Blocks[id]; ok {
			d.Blocks[id] = parts
		} else {
			delete(d.Blocks, id)
		}
	}
	for _, op := range edits {
		note(op.Path)
		switch op.Kind {
		case "mkdir", "create", "symlink":
			if !pathsCopied {
				d.Paths = maps.Clone(prior.Paths)
				pathsCopied = true
			}
			d.Paths[op.Path] = current.Paths[op.Path]
			note(path.Dir(op.Path))
		}
	}
	return d
}
