package drive

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
)

// ServeHTTP assumes that the caller has authenticated the device and
// authorized access to this workspace. No listener is started by this package.
func (s *Store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(GzipHeader, "1")
	var body []byte
	var err error
	if r.Method == http.MethodPost && slices.Contains([]string{"/v1/mutations", "/v1/stable-mutations", "/v1/trash", "/v1/trash/restore"}, r.URL.Path) {
		in := http.MaxBytesReader(w, r.Body, maxRequest)
		if r.Header.Get("Content-Encoding") == "gzip" {
			var z *gzip.Reader
			if z, err = gzip.NewReader(in); err != nil {
				writeError(w, invalid)
				return
			}
			in = http.MaxBytesReader(w, z, maxRequest) // the limit counts what comes out
		}
		body, err = io.ReadAll(in)
		if err != nil || !utf8.Valid(body) || crowded(body) {
			writeError(w, invalid)
			return
		}
	}
	result, err := s.dispatch(r, body)
	if err != nil {
		writeError(w, err)
		return
	}
	out := io.Writer(w)
	if slices.Contains([]string{"/v1/read", "/v1/current", "/v1/list"}, r.URL.Path) && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		z, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		defer z.Close()
		out = z
	}
	if page, ok := result.(json.RawMessage); ok {
		_, _ = out.Write(page)
		return
	}
	// Every file, record and directory entry behind a receipt was synced before
	// it became visible, also one found again after a restart. Say so, because a
	// client cannot assume it of every server.
	if r.URL.Path == "/v1/mutations" || strings.HasPrefix(r.URL.Path, "/v1/mutations/") || r.URL.Path == "/v1/stable-mutations" && r.Method == http.MethodPost {
		w.Header().Set(SyncedHeader, "1")
	}
	_ = json.NewEncoder(out).Encode(result)
}

// crowded refuses more values than any valid request has. Go decodes a whole
// array before its length can be checked, and an empty operation is two bytes
// here but hundreds in memory.
func crowded(body []byte) bool {
	const most = 4096 // 64 operations with every field are about 1000
	values := 0
	for {
		text := bytes.IndexByte(body, '"')
		if text < 0 {
			return values+bytes.Count(body, []byte{','}) > most
		}
		if values += bytes.Count(body[:text], []byte{','}); values > most {
			return true
		}
		body = body[text+1:]
		for {
			end := bytes.IndexByte(body, '"')
			if end < 0 {
				return false // not JSON, the decoder says so
			}
			slashes := 0
			for slashes < end && body[end-1-slashes] == '\\' {
				slashes++
			}
			body = body[end+1:]
			if slashes%2 == 0 {
				break
			}
		}
	}
}

// GzipHeader says that this server reads compressed requests. File data
// travels as base64, so source code shrinks to about a third.
const GzipHeader = "X-Volumi-Gzip"

// SyncedHeader marks a receipt whose change is already on the server's disk.
const SyncedHeader = "X-Volumi-Synced"

const maxListBytes = 8 << 20

// Only the authenticated HTTP response needs the transient filesystem
// reading. Keep it separate from the quota and persisted store status.
type volumeStatus struct {
	Status
	ServerAvailableBytes *uint64 `json:"serverAvailableBytes,omitempty"`
	MaxNames             int     `json:"maxNames"`
	// Unlimited reports a storage format without a lifetime change limit.
	Unlimited bool `json:"unlimitedChanges,omitempty"`
	// WritableBytes is what new files may still take. It is less than the unused
	// quota, which includes what deletes and tidying up need.
	WritableBytes *int64 `json:"writableBytes,omitempty"`
	// With room=1 only: what growing changes may still add, and how many
	// changes the storage format still takes.
	Room        *int64 `json:"room,omitempty"`
	ChangesLeft *int   `json:"changesLeft,omitempty"`
	// RemovalsLeft counts deletes alone. That it is there also says that this
	// older format keeps room for them.
	RemovalsLeft *int `json:"removalsLeft,omitempty"`
}

func availableBytes(blocks, size uint64) *uint64 {
	if size == 0 || blocks > ^uint64(0)/size {
		return nil
	}
	n := blocks * size
	return &n
}

func (s *Store) volumeStatusLocked() volumeStatus {
	reply := volumeStatus{Status: s.status(), MaxNames: maxNodes, Unlimited: s.state.indexed()}
	reply.ServerAvailableBytes = s.diskFree()
	writable := s.writable()
	reply.WritableBytes = &writable
	return reply
}

// A listing is metadata for discovery. Use stat at the listing's revision
// for xattrs, which could otherwise be repeated for every hard link.
type listingEntry struct {
	Entry
	Xattrs *struct{} `json:"xattrs,omitempty"`
	Data   []byte    `json:"data,omitempty"`
}

// MaxListPage and MaxListNames bound the optional forms of a listing. A page
// shorter than its limit is the last one. A listing of names returns those that
// exist, so a missing one proves absence at that revision. With data=1 it also
// has the content of small readable files, until the total is reached.
const (
	MaxListPage  = 1024
	MaxListNames = 128
	MaxListFile  = 128 << 10
	maxListData  = 2 << 20
)

func (s *Store) listLocked(directory string, q url.Values) (json.RawMessage, error) {
	tree := s.state.Live
	limit := 0
	if q.Has("limit") {
		var err error
		if limit, err = strconv.Atoi(q.Get("limit")); err != nil || limit < 1 || limit > MaxListPage {
			return nil, invalid
		}
	}
	var names []string
	if q.Has("names") { // joined with the one character a name cannot hold
		names = strings.Split(q.Get("names"), "/")
	}
	after := q.Get("after")
	if len(names) > MaxListNames || len(names) > 0 && q.Has("limit") || after != "" && limit == 0 {
		return nil, invalid
	}
	var paths []string
	if len(names) > 0 {
		for _, name := range names {
			p := path.Join(directory, name)
			if name == "" || p == directory || path.Dir(p) != directory || path.Base(p) != name {
				return nil, invalid
			}
			if _, ok := tree.Paths[p]; ok {
				paths = append(paths, p)
			}
		}
	} else {
		if after != "" {
			after = path.Join(directory, after)
		}
		for name := range tree.Paths {
			if name != directory && name > after && path.Dir(name) == directory {
				paths = append(paths, name)
			}
		}
	}
	sort.Strings(paths)
	paths = slices.Compact(paths)
	if limit > 0 && len(paths) > limit {
		paths = paths[:limit]
	}
	// Buffer one capped page before sending HTTP headers. Count encoded
	// bytes so JSON escaping and multibyte filenames are covered.
	var page bytes.Buffer
	fmt.Fprintf(&page, `{"revision":%d,"entries":[`, s.state.Revision)
	const end = "]}\n"
	room := int64(0)
	if len(names) > 0 && q.Get("data") == "1" {
		room = maxListData
	}
	for i, name := range paths {
		child := tree.Nodes[tree.Paths[name]]
		child.Path = name
		entry := listingEntry{Entry: child}
		if child.Kind == "file" && child.Mode&0400 != 0 && child.Size <= min(room, MaxListFile) {
			var err error
			if entry.Data, err = s.fileRange(tree, child, 0, child.Size, nil); err != nil {
				return nil, err
			}
			room -= child.Size
		}
		item, err := json.Marshal(entry)
		if err != nil {
			return nil, err
		}
		if i != 0 {
			page.WriteByte(',')
		}
		if page.Len()+len(item)+len(end) > maxListBytes {
			return nil, tooBig
		}
		page.Write(item)
	}
	page.WriteString(end)
	return page.Bytes(), nil
}

func writeError(w http.ResponseWriter, err error) {
	var code problem
	if !errors.As(err, &code) {
		code = "EIO"
		if errors.Is(err, syscall.ENOSPC) {
			code = full
		}
	}
	status := http.StatusBadRequest
	switch code {
	case missing, "ENOATTR":
		status = http.StatusNotFound
	case forbidden, denied:
		status = http.StatusForbidden
	case stale, reused, exists, nonempty:
		status = http.StatusConflict
	case full:
		status = http.StatusInsufficientStorage
	case tooBig:
		status = http.StatusRequestEntityTooLarge
	case uncertain:
		status = http.StatusServiceUnavailable
	case "EIO":
		status = http.StatusInternalServerError
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]problem{"error": code})
}

func (s *Store) dispatch(r *http.Request, body []byte) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unpacked.hash, s.unpacked.inline = "", nil // read again from disk
	if s.lock == nil || (s.frozen && !s.retryBarrier) {
		return nil, uncertain
	}
	barrier := r.Method == http.MethodGet && r.URL.Path == "/v1/stable"
	if s.frozen && !barrier {
		return nil, uncertain
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, invalid
	}
	for _, values := range q {
		if len(values) != 1 {
			return nil, invalid
		}
	}
	if r.Method == http.MethodPost && (r.URL.Path == "/v1/mutations" || r.URL.Path == "/v1/stable-mutations") {
		var m Mutation
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if dec.Decode(&m) != nil || dec.Decode(new(any)) != io.EOF {
			return nil, invalid
		}
		if q.Has("post") && (q.Get("post") != "1" || len(q) != 1) {
			return nil, invalid
		}
		combined := r.URL.Path == "/v1/stable-mutations"
		if combined && (r.URL.RawQuery != "" || r.Header.Get("X-Volumi-Hold") == "") {
			return nil, invalid
		}
		receipt, err := s.mutate(r.Context(), m, digest(body), r.Header.Get(AcceptedHeader) == "1")
		if combined && err == nil {
			// A replay of an older receipt cannot certify a newer tree.
			if receipt.Revision != s.state.Revision {
				return nil, stale
			}
			// The receipt covers the whole tree: older blocks were checked by an
			// earlier barrier of this process and never change. GET /v1/stable
			// still reads all of them.
			if err := s.checkedBarrier(r.Context(), 0, s.proven); err != nil {
				return nil, err
			}
			return StableReceipt{Receipt: receipt, Stable: true}, nil
		}
		if err != nil || !q.Has("post") {
			return receipt, err
		}
		return s.postLocked(m, receipt, r.Header.Get("X-Volumi-Hold") != ""), nil
	}
	if r.URL.Path == "/v1/trash" || r.URL.Path == "/v1/trash/restore" {
		restore := r.URL.Path == "/v1/trash/restore"
		if len(q) != 0 || r.Method != http.MethodPost && (restore || r.Method != http.MethodGet) {
			return nil, invalid
		}
		if r.Method == http.MethodPost {
			return s.trash(r.Context(), body, restore)
		}
		return s.trashListLocked(), nil
	}
	if r.Method != http.MethodGet {
		return nil, invalid
	}
	if r.URL.Path == "/v1/stable-mutations" && r.URL.RawQuery == "" {
		return map[string]int{"stableMutations": 1}, nil
	}
	if r.URL.Path == "/v1/status" {
		reply := s.volumeStatusLocked()
		if q.Get("room") == "1" {
			room, err := s.roomNow()
			if err != nil {
				return nil, err
			}
			reply.Status, reply.Room = s.status(), &room
			if !s.state.indexed() {
				used := len(s.state.Receipts)
				left, removals := max(0, growing.changes()-used), maxReceipts-used
				reply.ChangesLeft, reply.RemovalsLeft = &left, &removals
			}
		}
		return reply, nil
	}
	if barrier {
		recovery := q.Get("recover") == "1"
		if s.frozen && !recovery {
			return nil, uncertain
		}
		if recovery {
			q.Del("recover")
		}
		var inode uint64
		if q.Has("inode") {
			inode, err = strconv.ParseUint(q.Get("inode"), 10, 64)
			if recovery || err != nil || inode == 0 {
				return nil, invalid
			}
			q.Del("inode")
		}
		rev := s.state.Revision
		if !recovery || len(q) != 0 {
			requested, err := strconv.ParseUint(q.Get("revision"), 10, 64)
			if err != nil || len(q) != 1 {
				return nil, invalid
			}
			if requested != rev {
				return nil, stale
			}
		}
		if inode != 0 && s.state.Live.Nodes[inode].Kind != "file" {
			return nil, invalid
		}
		if err := s.checkedBarrier(r.Context(), inode, nil); err != nil {
			return nil, err
		}
		if s.frozen {
			// The same owner still holds the publication lock. No mutation
			// was admitted while this entire revision was revalidated.
			s.frozen, s.retryBarrier = false, false
			s.notifyLocked()
		}
		if inode != 0 {
			return map[string]any{"revision": rev, "fileStable": true, "inode": inode}, nil
		}
		return stableEvidence{Revision: rev, Stable: true}, nil
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/v1/mutations/"); ok {
		if !validID(id) {
			return nil, invalid
		}
		receipt, found, err := s.receipt(id)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, missing
		}
		return receipt, nil
	}
	if r.URL.Path == "/v1/current" {
		return s.currentLocked(q)
	}
	if r.URL.Path == "/v1/inspect" {
		return s.inspectLocked(q)
	}
	// Resolve a directory handle and a single component under one publication
	// lock. A missing child is distinct from an unsupported endpoint.
	if r.URL.Path == "/v1/lookup" {
		p, name := q.Get("path"), q.Get("name")
		id, err := strconv.ParseUint(q.Get("inode"), 10, 64)
		if err != nil || id < 2 || len(q) != 3 || !validPath(p) || name == "" || name == "." || name == ".." || strings.Contains(name, "/") || !validPath(path.Join(p, name)) {
			return nil, invalid
		}
		tree := s.state.Live
		if err := tree.parent(p); err != nil {
			if err == missing {
				return nil, stale
			}
			return nil, err
		}
		if tree.Paths[p] != id {
			return nil, stale
		}
		child := path.Join(p, name)
		if err := tree.parent(child); err != nil {
			return nil, err
		}
		parent := tree.Nodes[id]
		parent.Path = p
		parent.Xattrs = nil
		result := Lookup{Parent: parent}
		if inode, ok := tree.Paths[child]; ok {
			e := tree.Nodes[inode]
			e.Path = child
			e.Xattrs = nil
			result.Child = &e
		}
		result.Found = result.Child != nil
		return result, nil
	}
	if r.URL.Path != "/v1/stat" && r.URL.Path != "/v1/list" && r.URL.Path != "/v1/read" {
		return nil, missing
	}
	p := q.Get("path")
	if !validPath(p) {
		return nil, invalid
	}
	tree := s.state.Live
	if err := tree.parent(p); err != nil {
		return nil, err
	}
	entry, ok := tree.Nodes[tree.Paths[p]]
	if !ok {
		return nil, missing
	}
	entry.Path = p
	if q.Has("revision") {
		revision, err := strconv.ParseUint(q.Get("revision"), 10, 64)
		if err != nil {
			return nil, invalid
		}
		if revision != s.state.Revision {
			return nil, stale
		}
	}
	switch r.URL.Path {
	case "/v1/stat":
		return entry, nil
	case "/v1/list":
		if entry.Kind != "dir" {
			return nil, notDir
		}
		if entry.Mode&0500 != 0500 {
			return nil, denied
		}
		return s.listLocked(p, q)
	default:
		if entry.Kind == "dir" {
			return nil, isDir
		}
		if entry.Kind != "file" {
			return nil, invalid
		}
		if entry.Mode&0400 == 0 {
			return nil, denied
		}
		version, err := strconv.ParseUint(q.Get("version"), 10, 64)
		if err != nil {
			return nil, invalid
		}
		// Separate inodes can share a commit version. A rename over the
		// queried path must invalidate a cached reference to the old inode.
		inode, err := strconv.ParseUint(q.Get("inode"), 10, 64)
		if err != nil || inode < 2 {
			return nil, invalid
		}
		if inode != entry.Inode || version != entry.Version {
			return nil, stale
		}
		offset, err := strconv.ParseInt(q.Get("offset"), 10, 64)
		if err != nil || offset < 0 {
			return nil, invalid
		}
		length, err := strconv.ParseInt(q.Get("length"), 10, 64)
		if err != nil || length < 0 || length > MaxRange {
			return nil, invalid
		}
		start := min(offset, entry.Size)
		end := min(start+length, entry.Size)
		part, err := s.fileRange(s.state.Live, entry, start, end, nil)
		if err != nil {
			return nil, err
		}
		return Range{part, digest(part), version, end == entry.Size}, nil
	}
}

// cancelled reports that a check merely stopped because its client went away.
// Nothing failed, so it must not freeze the store. Joined errors count only
// when every one of them is the cancellation.
func cancelled(err error) bool {
	if group, ok := err.(interface{ Unwrap() []error }); ok {
		return !slices.ContainsFunc(group.Unwrap(), func(child error) bool { return !cancelled(child) })
	}
	return err == context.Canceled || err == context.DeadlineExceeded
}

// Every constituent error must qualify. A simultaneous bad digest or
// unknown close error must not be cleared by the transient-error retry.
func retryableSync(err error) bool {
	if group, ok := err.(interface{ Unwrap() []error }); ok {
		children := group.Unwrap()
		for _, child := range children {
			if !retryableSync(child) {
				return false
			}
		}
		return len(children) > 0
	}
	if child := errors.Unwrap(err); child != nil {
		return retryableSync(child)
	}
	return err == syscall.EIO || err == syscall.ENOSPC
}

// StableReceipt is returned only after the whole revision barrier succeeds.
type StableReceipt struct {
	Receipt
	Stable bool `json:"stable"`
}

func (s *Store) checkedBarrier(ctx context.Context, inode uint64, proven map[string]bool) error {
	err := s.syncNewLocked(ctx, inode, proven)
	if err != nil && !cancelled(err) {
		s.frozen = true
		s.retryBarrier = retryableSync(err)
		s.notifyLocked()
	}
	return err
}
