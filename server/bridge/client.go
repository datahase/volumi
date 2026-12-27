// Package bridge adapts the private Volumi HTTP API for a synthetic local mount.
package bridge

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"volumi.local/server/drive"
)

const MaxTransfer = drive.MaxRange

var errRejected = errors.New("Volumi mutation was rejected")

// The gateway refused this device before the store saw the request. That
// settles a first attempt, but says nothing about an earlier one.
var errRefused = fmt.Errorf("Volumi mutation was refused: %w", os.ErrPermission)

// ErrStale is a conflict where the server proved that it applied nothing: it
// looks for the ID first, and refuses the revision before it touches anything.
var ErrStale = fmt.Errorf("%w: another change came first", ErrConflict)
var ErrUpstream = errors.New("Volumi request failed or returned invalid data")

// ErrUnreachable is the subset of ErrUpstream where no answer arrived or the
// server reported itself unavailable. It says nothing about what committed.
var ErrUnreachable = fmt.Errorf("%w: server unreachable", ErrUpstream)

func unavailable(status int) bool {
	return status == 500 || status == 502 || status == 503 || status == 504
}

type Client struct {
	activeWrite                atomic.Pointer[writeActivity]
	combinedQueue              bool
	patient                    bool // whole batches, never an interactive write
	retryStale                 bool
	holdFault                  atomic.Bool
	away                       atomic.Bool // no answer to the last request
	receiptSynced              atomic.Bool
	gzip                       atomic.Bool // the server reads compressed requests
	lastValidated              atomic.Int64
	hold                       string
	held                       bool
	postParent                 drive.Entry
	postCapacity               drive.Status
	journalEndpoint            string
	origin                     string // identity pinned by the first ticket, see bindOrigin
	metrics                    journalMetrics
	cache                      cleanCache
	mu                         sync.Mutex
	journal                    *journal
	endpoint, workspace, token string
	http                       *http.Client
}

func New(endpoint, workspace, token string) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" ||
		u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || workspace == "" || token == "" {
		return nil, errors.New("expected a private endpoint, workspace and device token")
	}
	addr, err := netip.ParseAddrPort(u.Host)
	if err != nil || !addr.Addr().Is4() || addr.Port() == 0 {
		return nil, errors.New("expected numeric IPv4 address and port")
	}
	ip := addr.Addr()
	private := ip.IsLoopback() || ip.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip)
	if !(u.Scheme == "http" && ip.IsLoopback() || u.Scheme == "https" && private) {
		return nil, errors.New("use loopback HTTP or private HTTPS")
	}
	return &Client{journalEndpoint: endpoint, endpoint: endpoint, workspace: workspace, token: token, http: &http.Client{
		Timeout:       8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13}, MaxConnsPerHost: 8, MaxIdleConnsPerHost: 8, IdleConnTimeout: 15 * time.Second},
	}}, nil
}

// acceptedKey marks requests that repeat a change or send one that this Mac has
// confirmed already, see drive.AcceptedHeader.
type acceptedKey struct{}

func (c *Client) request(ctx context.Context, method, route string, body []byte, result any) (errResult error) {
	defer func() { c.away.Store(errors.Is(errResult, ErrUnreachable)) }()
	if c.held {
		start := time.Since(holdClock)
		defer func() {
			// A missing receipt is an answer: a lost hold is refused before the lookup.
			if errResult != nil && !(errors.Is(errResult, os.ErrNotExist) && strings.HasPrefix(route, "mutations/")) {
				c.holdFault.Store(true)
			} else {
				c.lastValidated.Store(int64(start))
			}
		}()
	}
	receipt := strings.HasPrefix(route, "mutations")
	if receipt {
		c.receiptSynced.Store(false)
	}
	packed := method == "POST" && len(body) > 1024 && c.gzip.Load()
	if packed {
		var z bytes.Buffer
		w, _ := gzip.NewWriterLevel(&z, gzip.BestSpeed)
		w.Write(body)
		w.Close()
		body = z.Bytes()
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+"/v1/"+route, bytes.NewReader(body))
	if err != nil {
		return ErrUpstream
	}
	if ctx.Value(acceptedKey{}) != nil {
		req.Header.Set(drive.AcceptedHeader, "1")
	}
	if packed {
		req.Header.Set("Content-Encoding", "gzip")
	}
	if c.hold != "" {
		req.Header.Set("X-Volumi-Hold", c.hold)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-Volumi-Workspace", c.workspace)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if req.Body != nil && req.Body != http.NoBody {
		req.Body = countedBody{req.Body, &c.cache.sent}
	}
	c.cache.requests.Add(1)
	client := c.http
	if req.URL.Path == "/v1/stable" && !req.URL.Query().Has("inode") || c.patient && req.URL.Path == "/v1/stable-mutations" {
		// A full scan can exceed a single RPC deadline. Preserve caller
		// cancellation and stay below the server's 30-second write timeout.
		client = &http.Client{Transport: c.http.Transport, CheckRedirect: c.http.CheckRedirect, Timeout: 25 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return ErrUnreachable
	}
	// Asked of every reply, because an older server may come back.
	c.gzip.Store(resp.Header.Get(drive.GzipHeader) == "1")
	resp.Body = countedBody{resp.Body, &c.cache.received}
	defer resp.Body.Close()
	if unavailable(resp.StatusCode) {
		return ErrUnreachable
	}
	if req.URL.Path == "/v1/lookup" {
		switch resp.StatusCode {
		case 200:
		case http.StatusBadRequest:
			var failure struct{ Error string }
			if json.NewDecoder(io.LimitReader(resp.Body, 1024)).Decode(&failure) == nil && failure.Error == "ENOTDIR" {
				return syscall.ENOTDIR
			}
			return os.ErrInvalid
		case http.StatusConflict:
			return ErrConflict
		case http.StatusForbidden:
			return os.ErrPermission
		default:
			return ErrUpstream
		}
	}
	boundList := req.URL.Path == "/v1/list" && req.URL.Query().Has("revision")
	if req.URL.Path == "/v1/stable" || boundList {
		if boundList {
			switch resp.StatusCode {
			case http.StatusForbidden:
				return os.ErrPermission
			case http.StatusNotFound:
				return os.ErrNotExist
			}
		}
		if resp.StatusCode == http.StatusConflict {
			var problem struct{ Error string }
			data, err := io.ReadAll(io.LimitReader(resp.Body, 1025))
			if err != nil || len(data) > 1024 || json.Unmarshal(data, &problem) != nil || problem.Error != "ESTALE" {
				return ErrUpstream
			}
			return ErrConflict
		}
		if resp.StatusCode != http.StatusOK {
			return ErrUpstream
		}
	}
	if method == "POST" && resp.StatusCode >= 400 && resp.StatusCode < 600 {
		return postFailure(resp.StatusCode, resp.Body)
	}
	switch resp.StatusCode {
	case 404:
		return os.ErrNotExist
	case 401, 403:
		return os.ErrPermission
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ErrUpstream
	}
	const maxResponse = 8 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return ErrUnreachable // connection lost inside the reply
	}
	if len(raw) > maxResponse || json.Unmarshal(raw, result) != nil {
		return ErrUpstream
	}
	if receipt, ok := result.(*drive.Receipt); ok {
		expected, err := json.Marshal(receipt)
		if err != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(expected, bytes.TrimSpace(raw)) {
			return ErrUpstream
		}
	}
	if receipt {
		c.receiptSynced.Store(resp.Header.Get(drive.SyncedHeader) == "1")
	}
	return nil
}

// RetryStale lets the caller decide again after ErrStale. Without it the change
// is kept as a conflict for a person to look at.
func (c *Client) RetryStale() { c.retryStale = true }

// Rejected reports a definite refusal. Nothing was applied.
func Rejected(err error) bool {
	return errors.Is(err, errRejected) && !errors.Is(err, ErrPending) && !errors.Is(err, ErrJournal)
}

// Away reports that the last request got no answer.
func (c *Client) Away() bool { return c.away.Load() }

// ReceiptSynced reports whether the server said that the change of the last
// successful mutation is on its disk. Ask only right after that mutation.
func (c *Client) ReceiptSynced() bool { return c.receiptSynced.Load() }

// A definite rejection can retire the only local copy of an intent.
// Match the complete bounded envelope emitted by drive.writeError.
func postFailure(status int, body io.Reader) error {
	raw, err := io.ReadAll(io.LimitReader(body, 1025))
	var problem struct {
		Error string `json:"error"`
	}
	if err != nil || len(raw) > 1024 || json.Unmarshal(raw, &problem) != nil {
		return ErrUpstream
	}
	canonical, err := json.Marshal(problem)
	if err != nil || !bytes.Equal(bytes.TrimSpace(raw), canonical) {
		return ErrUpstream
	}
	switch status {
	case http.StatusUnauthorized:
		if problem.Error == "EAUTH" {
			return errRefused
		}
	case http.StatusBadRequest:
		switch problem.Error {
		case "EINVAL", "ENOTDIR", "EISDIR":
			return errRejected
		}
	case http.StatusForbidden:
		if problem.Error == "EPERM" || problem.Error == "EACCES" {
			return errRejected
		}
	case http.StatusNotFound:
		switch problem.Error {
		case "ENOENT": // the server checked the revision first, so this is proven
			return errors.Join(errRejected, os.ErrNotExist)
		case "ENOATTR":
			return errRejected
		}
	case http.StatusConflict:
		switch problem.Error {
		case "EHELD": // another writer owns the drive
			return errRefused
		case "ESTALE":
			return ErrStale
		case "EIDREUSE":
			return ErrConflict
		case "EEXIST":
			return errRejected
		case "ENOTEMPTY":
			return errors.Join(errRejected, syscall.ENOTEMPTY)
		}
	case http.StatusRequestEntityTooLarge:
		if problem.Error == "EFBIG" {
			return errors.Join(errRejected, syscall.EFBIG)
		}
	case http.StatusInsufficientStorage:
		if problem.Error == "ENOSPC" {
			return errors.Join(errRejected, syscall.ENOSPC)
		}
	}
	return ErrUpstream
}

func (c *Client) Revision(ctx context.Context) (uint64, error) {
	var status struct{ Revision *uint64 }
	if err := c.request(ctx, "GET", "status", nil, &status); err != nil {
		return 0, err
	}
	if status.Revision == nil {
		return 0, ErrUpstream
	}
	return *status.Revision, nil
}

func (c *Client) Stat(ctx context.Context, name string) (drive.Entry, error) {
	return c.stat(ctx, name, "")
}

// StatAtRevision requires the server to resolve the path at one exact revision.
func (c *Client) StatAtRevision(ctx context.Context, name string, revision uint64) (drive.Entry, error) {
	return c.stat(ctx, name, "&revision="+strconv.FormatUint(revision, 10))
}

func (c *Client) stat(ctx context.Context, name, query string) (drive.Entry, error) {
	var item drive.Entry
	err := c.request(ctx, "GET", "stat?path="+url.QueryEscape(name)+query, nil, &item)
	if err == nil && (item.Path != name || item.Size < 0) {
		return item, ErrUpstream
	}
	return item, err
}

func (c *Client) List(ctx context.Context, name string) ([]drive.Entry, error) {
	var list drive.List
	err := c.request(ctx, "GET", "list?path="+url.QueryEscape(name), nil, &list)
	return list.Entries, err
}

// ListAtRevision binds the listing to the parent inspection. The server
// checks the revision under its publication lock. Require that same revision
// on the returned page even when zero. Malformed pages are never partial success.
func (c *Client) ListAtRevision(ctx context.Context, name string, revision uint64) ([]drive.Entry, error) {
	return c.listAt(ctx, name, revision, "", nil)
}

// ListNames lists the named children that exist, at one revision.
func (c *Client) ListNames(ctx context.Context, dir string, revision uint64, names []string) ([]drive.Entry, error) {
	if len(names) == 0 {
		return nil, nil
	}
	return c.listSome(ctx, dir, revision, names, nil)
}

// listSome lists only names, or the whole directory in pages when there are
// none. A server that does not know these parameters answers each request with
// the complete listing, so a caller may get more names than it asked for. Data
// receives the unchecked contents of small files if the server sends them.
func (c *Client) listSome(ctx context.Context, dir string, revision uint64, names []string, data map[string][]byte) ([]drive.Entry, error) {
	var out []drive.Entry
	for len(names) > 0 {
		query, count := "", 0
		for _, name := range names[:min(len(names), drive.MaxListNames)] {
			next := query + url.QueryEscape("/"+name)
			if count > 0 && len(next) > 3<<10 { // the server accepts 8 KiB of headers
				break
			}
			query, count = next, count+1
		}
		if query = "&names=" + query[len("%2F"):]; data != nil {
			query += "&data=1"
		}
		list, err := c.listAt(ctx, dir, revision, query, data)
		if err != nil || len(list) > count {
			return list, err
		}
		if out, names = append(out, list...), names[count:]; len(names) == 0 {
			return out, nil
		}
	}
	limit := "&limit=" + strconv.Itoa(drive.MaxListPage)
	for query := limit; ; {
		list, err := c.listAt(ctx, dir, revision, query, nil)
		if err != nil {
			return nil, err
		}
		if len(out) > 0 && len(list) > 0 && list[0].Path <= out[len(out)-1].Path {
			return list, nil // not a page, see above
		}
		out = append(out, list...)
		if len(list) != drive.MaxListPage {
			return out, nil
		}
		query = limit + "&after=" + url.QueryEscape(path.Base(list[len(list)-1].Path))
	}
}

// nameLimit is how many names a store may hold here. It stays below the
// server's limit, so that the server never refuses a change already saved.
func (c *Client) nameLimit(ctx context.Context) (int, error) {
	status := struct{ MaxNames int }{32768} // servers from before the field
	if err := c.request(ctx, "GET", "status", nil, &status); err != nil {
		return 0, err
	}
	if status.MaxNames < 64 {
		return 0, ErrUpstream
	}
	limit := min(status.MaxNames, maxNames)
	return limit - limit/64, nil
}

func (c *Client) listAt(ctx context.Context, name string, revision uint64, query string, data map[string][]byte) ([]drive.Entry, error) {
	var raw json.RawMessage
	route := "list?path=" + url.QueryEscape(name) + "&revision=" + strconv.FormatUint(revision, 10) + query
	if err := c.request(ctx, "GET", route, nil, &raw); err != nil {
		return nil, err
	}
	// Match the server's canonical list projection (xattrs excluded). This
	// also rejects repeated JSON keys rather than selecting their last value.
	type child struct {
		drive.Entry
		Xattrs *struct{} `json:"xattrs,omitempty"`
		Data   []byte    `json:"data,omitempty"`
	}
	var page struct {
		Revision *uint64 `json:"revision"`
		Entries  []child `json:"entries"`
	}
	if json.Unmarshal(raw, &page) != nil || page.Revision == nil || page.Entries == nil {
		return nil, ErrUpstream
	}
	canonical, err := json.Marshal(page)
	if err != nil || !bytes.Equal(raw, canonical) {
		return nil, ErrUpstream
	}
	if *page.Revision != revision {
		return nil, ErrConflict
	}
	entries := make([]drive.Entry, len(page.Entries))
	for i, item := range page.Entries {
		e := item.Entry
		if item.Xattrs != nil || e.Inode < 3 || e.Version == 0 || e.Version > revision || e.Links < 1 ||
			e.Size < 0 || e.Size > drive.MaxFile || e.Mode > 07777 || (e.Kind != "file" && e.Kind != "dir" && e.Kind != "symlink") ||
			e.Path == name || path.Dir(e.Path) != name || path.Clean(e.Path) != e.Path || len(path.Base(e.Path)) > 255 || strings.IndexByte(e.Path, 0) >= 0 ||
			(i > 0 && entries[i-1].Path >= e.Path) {
			return nil, ErrUpstream
		}
		entries[i] = e
		if data != nil && item.Data != nil {
			data[e.Path] = item.Data
		}
	}
	return entries, nil
}

func (c *Client) Read(ctx context.Context, item drive.Entry, offset int64, length int) ([]byte, error) {
	if offset < 0 || offset > item.Size || length < 0 || length > MaxTransfer || int64(length) > item.Size-offset {
		return nil, os.ErrInvalid
	}
	key, cacheable := keyFor(item, offset, length)
	if cacheable {
		if data := c.cache.lookup(key); data != nil {
			// The caller may hold an old Entry across rename, chmod, revocation
			// or a remote commit. Revalidate with the authenticated server.
			current, err := c.Stat(ctx, item.Path)
			if err != nil {
				return nil, err
			}
			if current.Mode&0400 == 0 {
				return nil, os.ErrPermission
			}
			live, ok := keyFor(current, offset, length)
			if !ok || live != key {
				return nil, ErrConflict
			}
			return c.cache.hit(data), nil
		}
	}
	data, err := c.readRemote(ctx, item, offset, length)
	if err == nil && cacheable {
		c.cache.put(key, data)
	}
	return data, err
}

func (c *Client) readRemote(ctx context.Context, item drive.Entry, offset int64, length int) ([]byte, error) {
	q := url.Values{"inode": {strconv.FormatUint(item.Inode, 10)}, "path": {item.Path}, "offset": {strconv.FormatInt(offset, 10)}, "length": {strconv.Itoa(length)}, "version": {strconv.FormatUint(item.Version, 10)}}
	var part drive.Range
	if err := c.request(ctx, "GET", "read?"+q.Encode(), nil, &part); err != nil {
		return nil, err
	}
	if len(part.Data) != length || part.Version != item.Version || part.EOF != (offset+int64(length) == item.Size) ||
		fmt.Sprintf("%x", sha256.Sum256(part.Data)) != part.Hash {
		return nil, ErrUpstream
	}
	return part.Data, nil
}

// Apply never blindly retries a transport error. Resolve a lost acknowledgement
// from the same mutation ID. An unresolved result fails the WebDAV request.
func (c *Client) Apply(ctx context.Context, revision uint64, op drive.Operation) error {
	return c.apply(ctx, revision, []drive.Operation{op}, false, nil)
}

// ApplyStable retains the exact journal request through receipt and sync.
func (c *Client) ApplyStable(ctx context.Context, revision uint64, op drive.Operation) error {
	return c.apply(ctx, revision, []drive.Operation{op}, true, nil)
}

// InitializeCreatedFile publishes data and the original mode in one catalog
// transaction. No intermediate writable mode is ever published.
func (c *Client) InitializeCreatedFile(ctx context.Context, revision uint64, e drive.Entry, data []byte, stable bool) error {
	return c.initializeCreatedFile(ctx, revision, e, data, stable, nil)
}
func (c *Client) initializeCreatedFile(ctx context.Context, revision uint64, e drive.Entry, data []byte, stable bool, post *drive.Entry) error {
	if e.Kind != "file" || e.Links != 1 || e.Size != 0 || e.Mode&0200 != 0 || e.Mode > 0777 || len(data) == 0 {
		return os.ErrPermission
	}
	return c.apply(ctx, revision, initialOps(e.Path, e.Mode, data), stable, post)
}
func initialOps(name string, mode uint32, data []byte) []drive.Operation {
	return []drive.Operation{{Kind: "chmod", Path: name, Mode: mode | 0200}, {Kind: "write", Path: name, Data: data}, {Kind: "chmod", Path: name, Mode: mode}}
}
func (c *Client) apply(ctx context.Context, revision uint64, ops []drive.Operation, stable bool, post *drive.Entry) error {
	return c.applyProjected(ctx, revision, ops, stable, post, nil)
}
func (c *Client) applyProjected(ctx context.Context, revision uint64, ops []drive.Operation, stable bool, post *drive.Entry, posts *[]drive.Entry) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.journal == nil || c.journal.frozen {
		return ErrJournal
	}
	if c.journal.current.State == "conflict" {
		return ErrConflict
	}
	w := c.journal.window
	group := metadataGroup(ops)
	if group && w == nil {
		return ErrJournal
	}
	meta := w != nil && !stable && (group || len(ops) == 1 && (ops[0].Kind == "create" || ops[0].Kind == "setattr"))
	if w != nil {
		if !c.Held() {
			return ErrConflict
		}
		if w.confirmed != nil {
			if err := c.checkConfirmed(); err != nil {
				return err
			}
			if w.confirmed.Revision != revision {
				return ErrConflict
			}
		} else if c.journal.current.State != "idle" {
			return ErrPending
		}
		if err := w.reserve(c.journal.directory); err != nil {
			return err
		}
	} else if c.journal.current.State != "idle" {
		return ErrPending
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	id := hex.EncodeToString(nonce[:])
	m := drive.Mutation{ID: id, ExpectedRevision: revision, Ops: ops}
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if meta && len(body) > 64<<10 {
		return os.ErrInvalid
	}
	if err := c.journal.publish(record{Workspace: c.workspace, Endpoint: c.journalEndpoint, State: "pending", Body: body, RequireSync: stable}); err != nil {
		return err
	}
	c.activeWrite.Store(&writeActivity{len(body)})
	defer c.activeWrite.Store(nil)
	if meta {
		return c.submitMetadata(ctx, m, post, posts)
	}
	return c.submit(ctx, m, false, post, posts)
}

// Stable serializes this client's mutation admissions with an exact-revision
// server barrier. Callers must keep admissions gated for a subsequent unmount.
func (c *Client) Stable(ctx context.Context, revision uint64) error {
	return c.barrier(ctx, revision, 0)
}

func (c *Client) CommitFile(ctx context.Context, revision, inode uint64) error {
	if inode == 0 {
		return os.ErrInvalid
	}
	return c.barrier(ctx, revision, inode)
}

func (c *Client) barrier(ctx context.Context, revision, inode uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	state, err := c.barrierState(inode)
	if err != nil {
		return err
	}
	switch state {
	case "pending":
		return ErrPending
	case "conflict":
		return ErrConflict
	case "idle":
	default:
		return ErrJournal
	}
	if inode != 0 {
		var ack struct {
			Revision   *uint64
			Inode      uint64
			FileStable bool
		}
		if err := c.request(ctx, "GET", "stable?revision="+strconv.FormatUint(revision, 10)+"&inode="+strconv.FormatUint(inode, 10), nil, &ack); err != nil {
			return err
		}
		if !ack.FileStable || ack.Inode != inode || ack.Revision == nil || *ack.Revision != revision {
			return ErrUpstream
		}
	} else if err := c.syncRevision(ctx, revision); err != nil {
		return err
	}
	if state, err := c.barrierState(inode); err != nil || state != "idle" {
		return ErrJournal
	}
	return nil
}

func (c *Client) syncRevision(ctx context.Context, revision uint64) error {
	var evidence struct {
		Revision *uint64
		Stable   bool
	}
	if err := c.request(ctx, "GET", "stable?revision="+strconv.FormatUint(revision, 10), nil, &evidence); err != nil {
		return err
	}
	if !evidence.Stable || evidence.Revision == nil || *evidence.Revision != revision {
		return ErrUpstream
	}
	return nil
}

// Capacity reports the workspace quota and accounted storage, including
// retained content. This does not measure free space on the backing disk.
func (c *Client) Capacity(ctx context.Context) (drive.Status, error) {
	var status struct {
		Revision    *uint64
		Used, Quota *int64
	}
	if err := c.request(ctx, "GET", "status", nil, &status); err != nil {
		return drive.Status{}, err
	}
	if status.Revision == nil || status.Used == nil || status.Quota == nil || *status.Quota <= 0 || *status.Used < 0 || *status.Used > *status.Quota {
		return drive.Status{}, ErrUpstream
	}
	return drive.Status{Revision: *status.Revision, Used: *status.Used, Quota: *status.Quota}, nil
}

func (c *Client) Lookup(ctx context.Context, dir string, inode uint64, name string) (drive.Lookup, error) {
	var r struct {
		Parent drive.Entry
		Found  *bool
		Child  *drive.Entry
	}
	q := url.Values{"path": {dir}, "inode": {strconv.FormatUint(inode, 10)}, "name": {name}}
	if err := c.request(ctx, "GET", "lookup?"+q.Encode(), nil, &r); err != nil {
		return drive.Lookup{}, err
	}
	if r.Parent.Path != dir || r.Parent.Inode != inode || r.Parent.Kind != "dir" || r.Found == nil || *r.Found != (r.Child != nil) {
		return drive.Lookup{}, ErrUpstream
	}
	if r.Child == nil {
		return drive.Lookup{}, os.ErrNotExist
	}
	if r.Child.Path != path.Join(dir, name) || r.Child.Inode < 2 || r.Child.Size < 0 {
		return drive.Lookup{}, ErrUpstream
	}
	return drive.Lookup{Parent: r.Parent, Found: true, Child: r.Child}, nil
}
