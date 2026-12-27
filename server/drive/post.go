package drive

import "path"

// postLocked is an optional projection of the published catalog. It is not
// part of the stored receipt or mutation digest. No later revision may supply
// attributes for an earlier receipt, even on a byte-exact duplicate POST.
func (s *Store) postLocked(m Mutation, r Receipt, held bool) any {
	if s.state.Revision != r.Revision || len(m.Ops) == 0 {
		return r
	}
	if held && len(m.Ops) >= 2 && len(m.Ops) <= 16 && (m.Ops[0].Kind == "write" || m.Ops[0].Kind == "create") {
		// Bounded metadata only. A later duplicate gets the receipt alone.
		tree := s.state.Live
		posts := make([]Entry, 0, len(m.Ops))
		seen := make(map[uint64]bool, len(m.Ops))
		for _, op := range m.Ops {
			e, ok := tree.Nodes[tree.Paths[op.Path]]
			if op.Kind != m.Ops[0].Kind || (op.Kind == "write" && len(op.Data) == 0) || (op.Kind == "create" && len(op.CreateVerifier) != 8) || !ok || e.Version != r.Revision ||
				e.Kind != "file" || e.Links != 1 || seen[e.Inode] || tree.parent(op.Path) != nil {
				return r
			}
			seen[e.Inode] = true
			e.Path = op.Path
			e.Xattrs = nil
			posts = append(posts, e)
		}
		return struct {
			Receipt
			Posts []Entry `json:"posts"`
		}{r, posts}
	}
	p := m.Ops[0].Path
	for _, op := range m.Ops {
		if op.Path != p {
			return r
		}
		switch op.Kind {
		case "create", "mkdir", "symlink", "write", "truncate", "chmod", "setattr":
		default:
			return r
		}
	}
	tree := s.state.Live
	if tree.parent(p) != nil {
		return r
	}
	e, ok := tree.Nodes[tree.Paths[p]]
	if !ok || e.Version != r.Revision {
		return r
	}
	e.Path = p
	result := struct {
		Receipt
		Post     Entry   `json:"post"`
		Parent   *Entry  `json:"parent,omitempty"`
		Capacity *Status `json:"capacity,omitempty"`
	}{Receipt: r, Post: e}
	if held {
		// The gateway has validated the hold. This header only selects
		// extra response fields. It is never an authorization decision here.
		parentPath := path.Dir(p)
		parent := tree.Nodes[tree.Paths[parentPath]]
		parent.Path = parentPath
		status := s.status()
		result.Parent, result.Capacity = &parent, &status
	}
	return result
}
