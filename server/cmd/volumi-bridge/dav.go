package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/webdav"
	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

func validResource(prefix string, u *url.URL) bool {
	if u == nil || !strings.HasPrefix(u.Path, prefix+"/") || u.RawQuery != "" || u.Fragment != "" ||
		!utf8.ValidString(u.Path) || strings.ContainsAny(u.Path, "\x00\\") {
		return false
	}
	return path.Clean(u.Path) == strings.TrimSuffix(u.Path, "/")
}

// The private control channel serializes reconciliation with complete DAV
// mutation handlers, including requests still buffering an upload.
type admission struct {
	sync.RWMutex
	prepared bool
}

func (a *admission) control(w http.ResponseWriter, r *http.Request, client *bridge.Client) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	reply := func(code int, state string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"state": state})
	}
	if !a.TryLock() {
		reply(503, "unavailable")
		return
	}
	defer a.Unlock()
	action := r.Header.Get("X-Volumi-Action")
	switch action {
	case "reconcile", "retry-pending":
		if a.prepared && action == "retry-pending" {
			reply(503, "unavailable")
			return
		}
		err := client.Reconcile(r.Context(), action == "retry-pending")
		if err != nil && !errors.Is(err, bridge.ErrConflict) && !errors.Is(err, bridge.ErrPending) {
			reply(503, "unavailable")
			return
		}
	case "prepare-unmount", "resume":
	default:
		reply(400, "unavailable")
		return
	}
	state, err := client.VerifiedState()
	if err != nil {
		reply(503, "unavailable")
		return
	}
	if action == "prepare-unmount" {
		a.prepared = true
		reply(200, state)
		return
	}
	if action == "resume" {
		a.prepared = false
	}
	if state != "idle" {
		reply(409, state)
		return
	}
	reply(200, state)
}

func newHandler(host, prefix, control string, client *bridge.Client) http.Handler {
	locks := webdav.NewMemLS()
	slots := make(chan struct{}, 8)
	writer := make(chan struct{}, 1)
	var gate admission
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host || !validResource(prefix, r.URL) || r.Header.Get("Origin") != "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == "POST" {
			if control == "" || r.URL.Path != prefix+"/" || r.ContentLength != 0 ||
				subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Volumi-Control")), []byte(control)) != 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			gate.control(w, r, client)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fs := &remoteFS{client: client, method: r.Method}
		switch r.Method {
		case "OPTIONS":
			w.Header().Set("Allow", "OPTIONS, GET, HEAD, PROPFIND, MKCOL, PUT, DELETE, MOVE, LOCK, UNLOCK")
			w.Header().Set("DAV", "1, 2")
			w.WriteHeader(http.StatusOK)
			return
		case "HEAD", "GET", "UNLOCK":
		case "PROPFIND":
			if depth := r.Header.Get("Depth"); depth != "1" && depth != "0" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		case "PUT", "DELETE", "MKCOL", "MOVE", "LOCK":
			if !gate.TryRLock() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			defer gate.RUnlock()
			if gate.prepared {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			// Sample the server revision only after prior DAV submissions
			// finish. Hold the admission lock until the HTTP handler returns,
			// including while queued, so prepare-unmount cannot cross a writer.
			select {
			case writer <- struct{}{}:
				defer func() { <-writer }()
			case <-r.Context().Done():
				w.WriteHeader(http.StatusRequestTimeout)
				return
			}
			if r.Method == "MOVE" {
				u, err := url.Parse(r.Header.Get("Destination"))
				if err != nil || !validResource(prefix, u) || (u.Host != "" && u.Host != host) || u.User != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			revision, err := client.Revision(r.Context())
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			fs.revision = revision
			if r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != "" {
				name := path.Clean(strings.TrimPrefix(r.URL.Path, prefix))
				entry, err := client.Stat(r.Context(), name)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				tag, _ := info{entry}.ETag(r.Context())
				match, none := r.Header.Get("If-Match"), r.Header.Get("If-None-Match")
				if match != "" && (err != nil || match != "*" && match != tag) ||
					none != "" && (none != "*" || err == nil) {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Method == "PUT" {
			if r.Header.Get("Content-Range") != "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			// The upstream handler closes files even after a failed copy.
			// Buffer the complete body first so a truncated request cannot commit.
			data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bridge.MaxTransfer))
			if err != nil || (r.ContentLength >= 0 && int64(len(data)) != r.ContentLength) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			fs.size = len(data)
			r.Body = io.NopCloser(bytes.NewReader(data))
		} else {
			r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		}
		h := webdav.Handler{Prefix: prefix, FileSystem: fs, LockSystem: locks}
		h.ServeHTTP(w, r)
	})
}

type remoteFS struct {
	client   *bridge.Client
	revision uint64
	method   string
	size     int
}

func (f *remoteFS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	item, err := f.client.Stat(ctx, path.Clean(name))
	if err != nil {
		return nil, err
	}
	return info{item}, nil
}

func (f *remoteFS) Mkdir(ctx context.Context, name string, _ os.FileMode) error {
	return f.client.Apply(ctx, f.revision, drive.Operation{Kind: "mkdir", Path: path.Clean(name), Mode: 0700})
}

func (f *remoteFS) Rename(ctx context.Context, old, newName string) error {
	return f.client.Apply(ctx, f.revision, drive.Operation{Kind: "rename", Path: path.Clean(old), To: path.Clean(newName)})
}

func (f *remoteFS) RemoveAll(ctx context.Context, name string) error {
	// x/net/webdav calls RemoveAll before an overwrite MOVE. Let the drive
	// replace the destination in its single rename transaction instead.
	if f.method == "MOVE" {
		return nil
	}
	item, err := f.Stat(ctx, name)
	if err != nil {
		return err
	}
	kind := "unlink"
	if item.IsDir() {
		kind = "rmdir"
	}
	return f.client.Apply(ctx, f.revision, drive.Operation{Kind: kind, Path: path.Clean(name)})
}

type info struct{ entry drive.Entry }

func (i info) Name() string       { return path.Base(i.entry.Path) }
func (i info) Size() int64        { return i.entry.Size }
func (i info) ModTime() time.Time { return time.Unix(0, i.entry.ModifiedNs) }
func (i info) IsDir() bool        { return i.entry.Kind == "dir" }
func (i info) Sys() any           { return nil }
func (i info) Mode() os.FileMode {
	m := os.FileMode(i.entry.Mode & 0777)
	if i.IsDir() {
		m |= os.ModeDir
	}
	if i.entry.Kind == "symlink" {
		m |= os.ModeSymlink
	}
	return m
}
func (i info) ETag(context.Context) (string, error) {
	return fmt.Sprintf("\"%x-%x\"", i.entry.Inode, i.entry.Version), nil
}

type remoteFile struct {
	ctx       context.Context
	fs        *remoteFS
	metadata  info
	position  int64
	operation *drive.Operation
	children  []os.FileInfo
}

func (f *remoteFS) OpenFile(ctx context.Context, name string, flag int, _ os.FileMode) (webdav.File, error) {
	name = path.Clean(name)
	entry, err := f.client.Stat(ctx, name)
	file := &remoteFile{ctx: ctx, fs: f, metadata: info{entry}}
	if flag == os.O_RDONLY {
		if err != nil {
			return nil, err
		}
		if entry.Kind == "symlink" && (f.method == "GET" || f.method == "HEAD") {
			return nil, os.ErrPermission
		}
		return file, nil
	}
	if flag&os.O_CREATE == 0 || (f.method != "PUT" && f.method != "LOCK") {
		return nil, os.ErrPermission
	}
	op := drive.Operation{Kind: "replace", Path: name}
	if errors.Is(err, os.ErrNotExist) {
		op.Kind = "create"
		op.Mode = 0600
	} else if err != nil {
		return nil, err
	} else if entry.Kind != "file" || f.method == "LOCK" {
		return nil, os.ErrPermission
	}
	if f.method == "LOCK" {
		// LOCK ignores Close errors. Commit an empty resource before returning.
		if err := f.client.Apply(ctx, f.revision, op); err != nil {
			return nil, err
		}
	} else {
		file.operation = &op
	}
	return file, nil
}

func (f *remoteFile) Write(data []byte) (int, error) {
	if f.operation == nil || len(data) > f.fs.size-len(f.operation.Data) {
		return 0, os.ErrInvalid
	}
	f.operation.Data = append(f.operation.Data, data...)
	return len(data), nil
}
func (f *remoteFile) Close() error {
	if f.operation == nil {
		return nil
	}
	op := f.operation
	f.operation = nil
	if len(op.Data) != f.fs.size {
		return io.ErrUnexpectedEOF
	}
	return f.fs.client.Apply(f.ctx, f.fs.revision, *op)
}

func (f *remoteFile) Stat() (os.FileInfo, error) {
	if f.operation != nil {
		// PUT asks for an ETag before Close. Complete the checked, bounded
		// write first and fetch the server-assigned inode and version.
		name := f.operation.Path
		if err := f.Close(); err != nil {
			return nil, err
		}
		entry, err := f.fs.client.Stat(f.ctx, name)
		if err != nil || entry.Version != f.fs.revision+1 || entry.Size != int64(f.fs.size) {
			return nil, bridge.ErrUpstream
		}
		return info{entry}, nil
	}
	return f.metadata, nil
}
func (f *remoteFile) Read(p []byte) (int, error) {
	if f.metadata.entry.Kind != "file" {
		return 0, os.ErrPermission
	}
	if f.position >= f.metadata.Size() {
		return 0, io.EOF
	}
	length := min(int64(len(p)), f.metadata.Size()-f.position, int64(bridge.MaxTransfer))
	if length == 0 {
		return 0, nil
	}
	data, err := f.fs.client.Read(f.ctx, f.metadata.entry, f.position, int(length))
	if err != nil {
		return 0, err
	}
	f.position += length
	return copy(p, data), nil
}
func (f *remoteFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += f.position
	case io.SeekEnd:
		offset += f.metadata.Size()
	default:
		return 0, os.ErrInvalid
	}
	if offset < 0 || offset > drive.MaxFile {
		return 0, os.ErrInvalid
	}
	f.position = offset
	return offset, nil
}
func (f *remoteFile) Readdir(count int) ([]os.FileInfo, error) {
	if !f.metadata.IsDir() {
		return nil, os.ErrInvalid
	}
	if f.children == nil {
		entries, err := f.fs.client.List(f.ctx, f.metadata.entry.Path)
		if err != nil {
			return nil, err
		}
		f.children = make([]os.FileInfo, 0, len(entries))
		for _, child := range entries {
			if path.Dir(child.Path) != f.metadata.entry.Path || path.Clean(child.Path) != child.Path || child.Path == "/" {
				return nil, bridge.ErrUpstream
			}
			f.children = append(f.children, info{child})
		}
	}
	if count > 0 && len(f.children) == 0 {
		return nil, io.EOF
	}
	if count <= 0 || count > len(f.children) {
		count = len(f.children)
	}
	batch := f.children[:count]
	f.children = f.children[count:]
	return batch, nil
}
