package drive

import (
	"bytes"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"
)

// logDelta describes one transaction, relative to its immediate predecessor.
// As with difference, the result borrows immutable catalog values until encoded.
// Only mutation.apply's complete insertion and value edit lists are sufficient
// to identify every changed inode without enumerating either namespace.
func logDelta(previous, current tree, edits []Operation) tree {
	if len(edits) == 0 {
		return difference(previous, current)
	}
	for _, op := range edits {
		id := current.Paths[op.Path]
		e, ok := current.Nodes[id]
		if !ok || e.Kind == "file" && e.Links != 1 {
			return difference(previous, current)
		}
		switch op.Kind {
		case "create", "mkdir", "symlink":
			if previous.Paths[op.Path] != 0 {
				return difference(previous, current)
			}
		case "write", "replace", "truncate", "setattr", "chmod", "utimes", "setxattr", "removexattr":
			if old := previous.Paths[op.Path]; old != 0 && old != id {
				return difference(previous, current)
			}
		default:
			return difference(previous, current)
		}
	}
	empty := tree{Paths: map[string]uint64{}, Nodes: map[uint64]Entry{}, Blocks: map[uint64][]string{}}
	return updateDelta(empty, previous, current, edits)
}

func validLogEntry(e Entry, parts []string, hasParts bool) bool {
	if e.Inode < 2 || e.Path != "" || e.Mode > 07777 || e.Xattrs == nil || len(e.Xattrs) > 64 ||
		e.Links < 1 || e.Size < 0 || e.Size > MaxFile || (len(e.CreateVerifier) != 0 && (e.Kind != "file" || len(e.CreateVerifier) != 8)) {
		return false
	}
	for k, v := range e.Xattrs {
		if len(k) == 0 || len(k) > 255 || strings.ContainsRune(k, 0) || len(v) > 65536 {
			return false
		}
	}
	if hasParts && (e.Kind != "file" || e.Size <= blockSize) {
		return false
	}
	switch e.Kind {
	case "dir":
		return e.Links >= 2 && e.Size == 0 && e.Target == "" && e.Hash == ""
	case "symlink":
		return e.Links == 1 && e.Size > 0 && e.Size <= 4096 && e.Size == int64(len(e.Target)) && !strings.ContainsRune(e.Target, 0) && e.Hash == ""
	case "file":
		if e.Target != "" || !validHash(e.Hash) {
			return false
		}
		if e.Size > blockSize && int64(len(parts)) != (e.Size+blockSize-1)/blockSize {
			return false
		}
		for _, key := range parts {
			if !validHash(key) {
				return false
			}
		}
		return true
	}
	return false
}

// applyLogDelta accepts a sparse overlay on a private, consistent block tree.
// The caller still checks revision ceilings, blob contents and the final catalog.
// Validate all changes before mutating anything. No published map may be shared.
func applyLogDelta(t *tree, d tree) error {
	if t == nil || t.Paths["/"] != 2 || t.Nodes[2].Kind != "dir" || d.Paths == nil || d.Nodes == nil ||
		len(d.Nodes) > 2*maxNodes || len(d.Paths) > 2*maxNodes {
		return corrupt
	}
	nextID := func(p string) uint64 {
		if id, ok := d.Paths[p]; ok {
			return id
		}
		return t.Paths[p]
	}
	nextNode := func(id uint64) Entry {
		if e, ok := d.Nodes[id]; ok {
			return e
		}
		return t.Nodes[id]
	}
	for id := range d.Blocks {
		if d.Nodes[id].Kind != "file" {
			return corrupt
		}
	}
	// Count only changed names. Directories have one name but persist 2 plus
	// their subdirectory count as the link count, so track both independently.
	names := make(map[uint64]int)
	subdirs := make(map[uint64]int)
	count := len(t.Paths)
	removedDirectory := false
	for p, id := range d.Paths {
		old := t.Paths[p]
		if !validPath(p) || p == "/" || old == id {
			return corrupt
		}
		if old != 0 {
			count--
			names[old]--
			if t.Nodes[old].Kind == "dir" {
				subdirs[t.Paths[path.Dir(p)]]--
				removedDirectory = true
			}
		}
		if id != 0 {
			e := nextNode(id)
			parent := nextID(path.Dir(p))
			if id < 3 || e.Inode != id || nextNode(parent).Kind != "dir" {
				return corrupt
			}
			count++
			names[id]++
			if e.Kind == "dir" {
				subdirs[parent]++
			}
		}
	}
	if count > maxNodes {
		return corrupt
	}
	if removedDirectory {
		// A directory removal, move or replacement can strand unchanged children.
		for p := range t.Paths {
			if _, changed := d.Paths[p]; changed || p == "/" {
				continue
			}
			parent := path.Dir(p)
			before, after := t.Paths[parent], nextID(parent)
			if nextNode(after).Kind != "dir" {
				return corrupt
			}
			if before != after && t.Nodes[t.Paths[p]].Kind == "dir" {
				subdirs[before]--
				subdirs[after]++
			}
		}
	}
	for id, e := range d.Nodes {
		old, found := t.Nodes[id]
		if id < 2 {
			return corrupt
		}
		if e.Inode == 0 {
			if id == 2 || !found || !reflect.DeepEqual(e, Entry{}) {
				return corrupt
			}
		} else {
			parts, present := d.Blocks[id]
			if id != e.Inode || !validLogEntry(e, parts, present) || found && (e.Kind != old.Kind || e.Version < old.Version) {
				return corrupt
			}
			if found && e.Version == old.Version {
				// Renames can stamp ctime while preserving the content version.
				old.ChangedNs = e.ChangedNs
				if !reflect.DeepEqual(old, e) || !slices.Equal(t.Blocks[id], parts) {
					return corrupt
				}
			}
		}
		names[id] += 0
	}
	for id := range subdirs {
		names[id] += 0
	}
	for id, change := range names {
		old, next := t.Nodes[id], nextNode(id)
		refs := old.Links
		if old.Kind == "dir" {
			refs = 1
		}
		refs += change
		switch next.Kind {
		case "":
			if refs != 0 || old.Kind == "dir" && old.Links+subdirs[id] != 2 {
				return corrupt
			}
		case "dir":
			links := old.Links
			if old.Inode == 0 {
				links = 2
			}
			if refs != 1 || next.Links != links+subdirs[id] {
				return corrupt
			}
		default:
			if refs != next.Links {
				return corrupt
			}
		}
	}
	for p, id := range d.Paths {
		if id == 0 {
			delete(t.Paths, p)
		} else {
			t.Paths[p] = id
		}
	}
	for id, e := range d.Nodes {
		delete(t.Blocks, id)
		if e.Inode == 0 {
			delete(t.Nodes, id)
			continue
		}
		if e.AccessedNs != nil {
			v := *e.AccessedNs
			e.AccessedNs = &v
		}
		e.CreateVerifier = bytes.Clone(e.CreateVerifier)
		e.Xattrs = maps.Clone(e.Xattrs)
		for k, v := range e.Xattrs {
			e.Xattrs[k] = bytes.Clone(v)
		}
		t.Nodes[id] = e
	}
	if len(d.Blocks) > 0 && t.Blocks == nil {
		t.Blocks = make(map[uint64][]string)
	}
	for id, parts := range d.Blocks {
		t.Blocks[id] = slices.Clone(parts)
	}
	return nil
}
