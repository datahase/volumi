package drive

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Trash is an ordinary folder at the top of the drive, one per action, with a
// note of where each item came from. Moving there and back changes names only,
// in one transaction: either every item moves or none does. Nothing here ever
// removes an item or replaces one.
const (
	trashPrefix = "/.volumi-trash-"
	trashNote   = "dev.volumi.trash"
	// A mutation holds 64 operations. Two of them make the folder and its note.
	maxTrash     = 62
	maxTrashList = 1000
)

type trashOrigin struct {
	At    int64             `json:"at"`
	Items map[string]string `json:"items"` // name in this folder to original path
}

type trashRestore struct {
	Path string `json:"path"`
	// To is needed for items without a note, and for another destination.
	To string `json:"to,omitempty"`
}

type trashRequest struct {
	ID               string         `json:"id"`
	ExpectedRevision uint64         `json:"expectedRevision"`
	Paths            []string       `json:"paths,omitempty"`
	Items            []trashRestore `json:"items,omitempty"`
}

type trashItem struct {
	Path      string `json:"path"`
	Origin    string `json:"origin,omitempty"`
	Kind      string `json:"kind"`
	TrashedNs int64  `json:"trashedNs,omitempty"`
	Bytes     int64  `json:"bytes"`
	Names     int    `json:"names"`
}

type trashList struct {
	Revision uint64      `json:"revision"`
	Items    []trashItem `json:"items"`
	More     bool        `json:"more"`
}

func inTrash(p string) bool { return strings.HasPrefix(p, trashPrefix) }

func (t tree) origin(folder string) (o trashOrigin) {
	_ = json.Unmarshal(t.Nodes[t.Paths[folder]].Xattrs[trashNote], &o)
	return o
}

func (s *Store) trash(ctx context.Context, body []byte, restore bool) (Receipt, error) {
	var m trashRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if dec.Decode(&m) != nil || dec.Decode(new(any)) != io.EOF || !validID(m.ID) {
		return Receipt{}, invalid
	}
	// The operations depend on the tree, so settle a repeated or outdated
	// request before looking at it. mutate decides both again.
	fingerprint := digest(body)
	if old, ok, err := s.receipt(m.ID); err != nil || ok {
		if err == nil && old.Digest != fingerprint {
			err = reused
		}
		if err != nil {
			return Receipt{}, err
		}
		return old, nil
	}
	if m.ExpectedRevision != s.state.Revision {
		return Receipt{}, stale
	}
	var ops []Operation
	var err error
	if restore {
		ops, err = s.state.Live.untrash(m)
	} else {
		ops, err = s.state.Live.trash(m)
	}
	if err != nil {
		return Receipt{}, err
	}
	return s.mutate(ctx, Mutation{m.ID, m.ExpectedRevision, ops}, fingerprint, false)
}

func (t tree) trash(m trashRequest) ([]Operation, error) {
	if len(m.Paths) == 0 || len(m.Paths) > maxTrash || len(m.Items) != 0 {
		return nil, invalid
	}
	folder := trashPrefix + digest([]byte(m.ID))[:32]
	note := trashOrigin{time.Now().UnixNano(), map[string]string{}}
	var moves []Operation
	for _, p := range m.Paths {
		if !validPath(p) {
			return nil, invalid
		}
		if p == "/" || inTrash(p) {
			return nil, forbidden
		}
		name := path.Base(p)
		for i := 2; note.Items[name] != ""; i++ {
			prefix := strconv.Itoa(i) + " "
			name = prefix + path.Base(p)
			if len(name) > 255 {
				return nil, invalid
			}
		}
		note.Items[name] = p
		moves = append(moves, Operation{Kind: "rename", Path: p, To: folder + "/" + name, fresh: true})
	}
	data, err := json.Marshal(note)
	if err != nil {
		return nil, err
	}
	if len(data) > 65536 {
		return nil, tooBig // send fewer items at once
	}
	return append([]Operation{
		{Kind: "mkdir", Path: folder, Mode: 0700},
		{Kind: "setxattr", Path: folder, Key: trashNote, Data: data},
	}, moves...), nil
}

func (t tree) untrash(m trashRequest) ([]Operation, error) {
	if len(m.Items) == 0 || len(m.Items) > maxTrash || len(m.Paths) != 0 {
		return nil, invalid
	}
	var ops []Operation
	for _, item := range m.Items {
		folder := path.Dir(item.Path)
		if !validPath(item.Path) || !inTrash(folder) || path.Dir(folder) != "/" {
			return nil, invalid
		}
		to := item.To
		if to == "" {
			to = t.origin(folder).Items[path.Base(item.Path)]
		}
		if to == "" || inTrash(to) {
			return nil, invalid
		}
		// The empty folder and its note stay. They let a later look at the
		// drive tell an emptied action from a lost one, and cost one name.
		ops = append(ops, Operation{Kind: "rename", Path: item.Path, To: to, fresh: true})
	}
	return ops, nil
}

func (s *Store) trashListLocked() trashList {
	t := s.state.Live
	found := map[string]*trashItem{}
	for p, id := range t.Paths {
		if !inTrash(p) {
			continue
		}
		parts := strings.SplitN(p[1:], "/", 3)
		if len(parts) < 2 {
			continue
		}
		key := "/" + parts[0] + "/" + parts[1]
		item := found[key]
		if item == nil {
			item = &trashItem{Path: key}
			found[key] = item
		}
		item.Names++
		item.Bytes += t.Nodes[id].Size
	}
	notes := map[string]trashOrigin{}
	list := trashList{Revision: s.state.Revision, Items: []trashItem{}}
	for key, item := range found {
		folder := path.Dir(key)
		note, ok := notes[folder]
		if !ok {
			note = t.origin(folder)
			notes[folder] = note
		}
		item.Kind = t.Nodes[t.Paths[key]].Kind
		item.Origin, item.TrashedNs = note.Items[path.Base(key)], note.At
		list.Items = append(list.Items, *item)
	}
	sort.Slice(list.Items, func(i, j int) bool {
		a, b := list.Items[i], list.Items[j]
		return a.TrashedNs > b.TrashedNs || a.TrashedNs == b.TrashedNs && a.Path < b.Path
	})
	if list.More = len(list.Items) > maxTrashList; list.More {
		list.Items = list.Items[:maxTrashList]
	}
	return list
}
