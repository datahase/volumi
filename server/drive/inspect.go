package drive

import (
	"net/url"
	"path"
	"strconv"
	"strings"
)

// inspectLocked binds a handle and optional single component to one exact
// revision. A stale handle is distinct from a missing child or endpoint.
func (s *Store) inspectLocked(q url.Values) (any, error) {
	p, name := q.Get("path"), q.Get("name")
	capacity := q.Get("capacity") == "1"
	id, err := strconv.ParseUint(q.Get("inode"), 10, 64)
	if err != nil || id < 2 || !validPath(p) || len(q) != 2 && !(len(q) == 3 && (q.Has("name") || capacity)) {
		return nil, invalid
	}
	if q.Has("name") && (name == "" || name == "." || name == ".." || strings.Contains(name, "/") || !validPath(path.Join(p, name))) {
		return nil, invalid
	}
	t := s.state.Live
	result := struct {
		Revision uint64  `json:"revision"`
		Matched  bool    `json:"matched"`
		Entry    *Entry  `json:"entry"`
		Found    bool    `json:"found"`
		Child    *Entry  `json:"child"`
		Capacity *Status `json:"capacity,omitempty"`
	}{Revision: s.state.Revision}
	if err := t.parent(p); err != nil {
		if err == missing {
			return result, nil
		}
		return nil, err
	}
	if t.Paths[p] != id {
		return result, nil
	}
	e := t.Nodes[id]
	e.Path = p
	result.Matched, result.Entry = true, &e
	if capacity {
		// The caller holds Store.mu, so quota accounting and attributes
		// describe exactly the same version, including retained blobs.
		status := s.status()
		result.Capacity = &status
	}
	if name != "" && e.Kind == "dir" {
		child := path.Join(p, name)
		if err := t.parent(child); err != nil {
			return nil, err
		}
		if inode, found := t.Paths[child]; found {
			entry := t.Nodes[inode]
			entry.Path = child
			result.Found, result.Child = true, &entry
		}
	}
	return result, nil
}
