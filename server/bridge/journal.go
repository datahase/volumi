package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"volumi.local/server/drive"
)

var (
	ErrJournal  = errors.New("bridge journal is missing, unsafe or damaged")
	ErrConflict = errors.New("bridge journal conflict, preserve pending operation")
	ErrPending  = errors.New("bridge operation unresolved, retry with the same journal")
)

const maxRecord = 9 << 20

type record struct {
	// Set only after validating the ID, revision and exact request digest.
	ReceiptSeen bool `json:",omitempty"`
	RequireSync bool `json:",omitempty"`
	Workspace   string
	Endpoint    string `json:",omitempty"`
	State       string
	Body        []byte
}

type journalMetrics struct {
	files, fileNS, dirs, dirNS, checks, checkNS, stages, waitNS, reused atomic.Uint64
	pending, idle, receipt, conflict, dirReused                         atomic.Uint64
}

type stagedIdle struct {
	info os.FileInfo
	raw  []byte
	err  error
}

type journal struct {
	window              *metadataWindow
	durable, authorized bool
	requiredTicket      *holdTicket
	metrics             *journalMetrics
	staged              *stagedIdle
	syncedIdle          os.FileInfo
	frozen              bool
	directory           *os.File
	current             record
}

func owned(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Getuid()) && (info.IsDir() && info.Mode().Perm() == 0700 ||
		info.Mode().IsRegular() && info.Mode().Perm() == 0600 && st.Nlink == 1)
}

func validateLocation(root string) error {
	parent := filepath.Dir(root)
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" || resolved != parent {
		return ErrJournal
	}
	info, err := os.Lstat(parent)
	if err != nil || !info.IsDir() || !owned(info) {
		return ErrJournal
	}
	return nil
}

func readRecord(root, workspace string) (record, error) {
	return readCheckedRecord(root, workspace, nil, nil)
}

func readCheckedRecord(root, workspace string, locked *os.File, syncedIdle os.FileInfo) (record, error) {
	var r record
	if err := validateLocation(root); err != nil {
		return r, err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || !owned(info) {
		return r, ErrJournal
	}
	if locked != nil {
		dir, err := locked.Stat()
		if err != nil || !os.SameFile(dir, info) {
			return r, ErrJournal
		}
	}
	f, err := os.OpenFile(filepath.Join(root, "request"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return r, ErrJournal
	}
	defer f.Close()
	if info, err = f.Stat(); err != nil || !info.Mode().IsRegular() {
		return r, ErrJournal
	}
	// A status reader holds no lock. The writer may replace the record during
	// the open, and then this one has no name left. It is still complete, and
	// was current a moment ago. Retrying is no help: ext4 can return such a
	// file for as long as it takes to finish the rename.
	replaced := locked == nil && info.Sys().(*syscall.Stat_t).Nlink == 0 &&
		info.Sys().(*syscall.Stat_t).Uid == uint32(os.Getuid()) && info.Mode().Perm() == 0600
	if !replaced && !owned(info) {
		return r, ErrJournal
	}
	if syncedIdle != nil && (!os.SameFile(info, syncedIdle) || !info.ModTime().Equal(syncedIdle.ModTime()) || info.Size() != syncedIdle.Size()) {
		return r, ErrJournal
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxRecord+1))
	if err != nil || len(raw) > maxRecord || len(raw) <= sha256.Size {
		return r, ErrJournal
	}
	digest := sha256.Sum256(raw[sha256.Size:])
	if !bytes.Equal(raw[:sha256.Size], digest[:]) || json.Unmarshal(raw[sha256.Size:], &r) != nil ||
		r.Workspace != workspace || workspace == "" {
		return r, ErrJournal
	}
	if r.ReceiptSeen && !r.RequireSync {
		return r, ErrJournal
	}
	switch r.State {
	case "idle":
		if r.RequireSync || len(r.Body) != 0 {
			return r, ErrJournal
		}
	case "pending", "conflict":
		var m drive.Mutation
		if json.Unmarshal(r.Body, &m) != nil || len(m.ID) != 32 || !validOps(m.Ops) {
			return r, ErrJournal
		}
		// Only the exact wire shape emitted by the batch clients is replayable.
		// Reject unknown fields and noncanonical/duplicate JSON keys as well.
		if len(m.Ops) > 1 && (m.Ops[0].Kind == "write" || m.Ops[0].Kind == "create") {
			canonical, err := json.Marshal(m)
			if err != nil || !bytes.Equal(canonical, r.Body) || r.RequireSync {
				return r, ErrJournal
			}
		}
		for _, ch := range m.ID {
			if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
				return r, ErrJournal
			}
		}
	default:
		return r, ErrJournal
	}
	return r, nil
}

// Status reads only the atomically published record. It never sends a request.
func Status(root, workspace string) (string, error) {
	r, err := readRecord(root, workspace)
	return r.State, err
}

func openJournal(root, workspace, endpoint string) (*journal, error) {
	return openMeasuredJournal(root, workspace, endpoint, &journalMetrics{})
}

func openMeasuredJournal(root, workspace, endpoint string, metrics *journalMetrics) (*journal, error) {
	if err := validateLocation(root); err != nil {
		return nil, err
	}
	err := os.Mkdir(root, 0700)
	fresh := err == nil
	if !fresh && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	d, err := os.OpenFile(root, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, ErrJournal
	}
	ok := false
	defer func() {
		if !ok {
			d.Close()
		}
	}()
	info, err := d.Stat()
	if err != nil || !owned(info) {
		return nil, ErrJournal
	}
	if err := syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, err
	}
	j := &journal{directory: d, metrics: metrics}
	if fresh {
		if err := j.publish(record{Workspace: workspace, State: "idle"}); err != nil {
			return nil, err
		}
	} else {
		j.current, err = readRecord(root, workspace)
		if err != nil {
			return nil, err
		}
		// Idle records hold no operation and can follow a loopback server
		// restart on a new port. Never infer a destination for old requests.
		if j.current.State != "idle" && (j.current.Endpoint == "" || j.current.Endpoint != endpoint) {
			return nil, ErrJournal
		}
		// A crash during publication may leave a staging file. Only the
		// committed, checksummed record is authoritative.
		pending := filepath.Join(root, "request.tmp")
		if info, err := os.Lstat(pending); err == nil {
			if !info.Mode().IsRegular() || !owned(info) || info.Size() > maxRecord {
				return nil, ErrJournal
			}
			if err := os.Remove(pending); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err := d.Sync(); err != nil {
			return nil, err
		}
	}
	parent, err := os.Open(filepath.Dir(root))
	if err != nil {
		return nil, err
	}
	if err = errors.Join(parent.Sync(), parent.Close()); err != nil {
		return nil, err
	}
	ok = true
	return j, nil
}

func encodeRecord(next record) ([]byte, error) {
	body, err := json.Marshal(next)
	if err != nil || len(body)+sha256.Size > maxRecord {
		return nil, ErrJournal
	}
	checksum := sha256.Sum256(body)
	return append(checksum[:], body...), nil
}

func (j *journal) syncDir() error {
	start := time.Now()
	err := j.directory.Sync()
	j.metrics.dirs.Add(1)
	j.metrics.dirNS.Add(uint64(time.Since(start)))
	return err
}

func (j *journal) writeTemp(f *os.File, raw []byte) error {
	_, err := f.Write(raw)
	if err == nil {
		start := time.Now()
		err = f.Sync()
		j.metrics.files.Add(1)
		j.metrics.fileNS.Add(uint64(time.Since(start)))
	}
	return errors.Join(err, f.Close())
}

// Prepare only bytes. Until publish renames the file and syncs its directory,
// the pending request remains authoritative, even across a process restart.
// The caller holds Client.mu until the single worker has returned.
func (j *journal) stageIdle(workspace string) stagedIdle {
	j.metrics.stages.Add(1)
	raw, err := encodeRecord(record{State: "idle", Workspace: workspace})
	if err != nil {
		return stagedIdle{err: err}
	}
	f, err := os.OpenFile(filepath.Join(j.directory.Name(), "request.tmp"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return stagedIdle{err: err}
	}
	info, err := f.Stat()
	if err != nil {
		return stagedIdle{err: errors.Join(err, f.Close())}
	}
	return stagedIdle{info: info, raw: raw, err: j.writeTemp(f, raw)}
}

// The staging file is never trusted by name. On conflict, rewrite and sync
// that same private inode before publishing the retained request instead.
func (j *journal) prepare(temp string, raw []byte) error {
	if j.staged == nil {
		f, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		return j.writeTemp(f, raw)
	}
	staged := j.staged
	j.staged = nil
	f, err := os.OpenFile(temp, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !owned(info) || !os.SameFile(staged.info, info) || info.Size() != int64(len(staged.raw)) {
		return errors.Join(ErrJournal, f.Close())
	}
	got := make([]byte, len(staged.raw))
	if _, err = f.ReadAt(got, 0); err != nil || !bytes.Equal(got, staged.raw) {
		return errors.Join(ErrJournal, f.Close())
	}
	if bytes.Equal(raw, staged.raw) {
		staged.info = info // post-write identity, size and modification time
		j.metrics.reused.Add(1)
		return f.Close()
	}
	if err = f.Truncate(0); err != nil {
		return errors.Join(err, f.Close())
	}
	return j.writeTemp(f, raw)
}

func (j *journal) publish(next record) (result error) {
	if j.durable && !j.authorized {
		return ErrJournal
	}
	defer func() {
		if result != nil {
			j.frozen = true
		}
	}()
	j.syncedIdle = nil
	staged := j.staged
	raw, err := encodeRecord(next)
	if err != nil {
		return err
	}
	root := j.directory.Name()
	temp := filepath.Join(root, "request.tmp")
	if err = j.prepare(temp, raw); err != nil {
		return err
	}
	if err = os.Rename(temp, filepath.Join(root, "request")); err != nil {
		return err
	}
	if err = j.syncDir(); err != nil {
		return err
	}
	j.current = next
	if j.window != nil {
		j.window.confirmed = nil
	}
	switch {
	case next.State == "idle":
		j.metrics.idle.Add(1)
		// Only a verified staging inode with completed file AND directory
		// syncs qualifies. Never reconstruct this proof from disk on reopen.
		if staged != nil && bytes.Equal(raw, staged.raw) {
			j.syncedIdle = staged.info
		}
	case next.State == "conflict":
		j.metrics.conflict.Add(1)
	case next.ReceiptSeen:
		j.metrics.receipt.Add(1)
	default:
		j.metrics.pending.Add(1)
	}
	return nil
}

// Open binds an exclusive journal to this client before it serves any writes.
// A missing receipt after restart requires explicit consent to replay.
func (c *Client) Open(ctx context.Context, root string, replay bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A previously closed durable client may retain a spent header. Never
	// use it to open another directory under the first owner's credentials.
	if c.journal != nil || (c.hold != "" && !c.held) {
		return ErrJournal
	}
	j, err := openMeasuredJournal(root, c.workspace, c.journalEndpoint, &c.metrics)
	if err != nil {
		return err
	}
	c.journal = j
	// Reconciliation can itself publish a mutation. Never let a different
	// helper mode bypass a durable writer's startup and queue checks.
	ticket, err := c.loadTicket(root)
	if err != nil || (ticket.phase != 0 && ticket.phase != holdReleased) {
		c.journal = nil
		return errors.Join(ErrJournal, j.directory.Close())
	}
	return c.reconcile(ctx, replay)
}

// OpenDurable takes sole ownership but does not contact the server or replay
// anything. The caller must check the FIFO, acquire/resume its durable hold
// and only then call Reconcile (with explicit consent for a replay).
func (c *Client) OpenDurable(ctx context.Context, root string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.journal != nil || c.hold != "" || c.held {
		return ErrJournal
	}
	j, err := openMeasuredJournal(root, c.workspace, c.journalEndpoint, &c.metrics)
	if err != nil {
		return err
	}
	j.durable = true
	c.journal = j
	return nil
}

// Reconcile checks a pending request under the same lock as Apply.
// Only explicitly requested replays may send the pinned request again.
func (c *Client) Reconcile(ctx context.Context, replay bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.verifiedState(); err != nil {
		return err
	}
	return c.reconcile(ctx, replay)
}

// PrepareCommit resolves pending receipts before the adapter takes a revision
// snapshot. An idle journal has already completed its publication sync. Read
// and check it here, leaving final verification to the mandatory CommitFile
// or Stable barrier. This preflight alone never certifies a stable revision.
func (c *Client) PrepareCommit(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.journal == nil {
		return ErrJournal
	}
	if err := c.flushConfirmed(); err != nil {
		return err
	}
	if _, err := c.checkRecord(c.journal.current.State != "idle"); err != nil {
		return err
	}
	return c.reconcile(ctx, false)
}

// VerifiedState revalidates the published record against the single owner's
// in-memory copy. The caller must gate new admissions for an unmount barrier.
func (c *Client) VerifiedState() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.verifiedState()
}

func (c *Client) verifiedState() (string, error) {
	if err := c.flushConfirmed(); err != nil {
		return "", err
	}
	return c.checkRecord(true)
}

// Client.mu excludes publication throughout both checks and the remote
// barrier. A held file commit can reuse the publication's directory sync
// while the same verified idle inode remains in the same locked directory.
// Always reread the record. Whole-workspace and recovery barriers sync anew.
func (c *Client) barrierState(inode uint64) (string, error) {
	j := c.journal
	if inode != 0 && c.Held() && j != nil && j.current.State == "idle" && j.syncedIdle != nil {
		return c.checkPublication(false, j.syncedIdle)
	}
	return c.verifiedState()
}

func (c *Client) checkRecord(syncDirectory bool) (string, error) {
	return c.checkPublication(syncDirectory, nil)
}

func (c *Client) checkPublication(syncDirectory bool, syncedIdle os.FileInfo) (string, error) {
	j := c.journal
	if j == nil || j.frozen {
		return "", ErrJournal
	}
	start := time.Now()
	published, err := readCheckedRecord(j.directory.Name(), c.workspace, j.directory, syncedIdle)
	j.metrics.checks.Add(1)
	j.metrics.checkNS.Add(uint64(time.Since(start)))
	if err != nil || published.ReceiptSeen != j.current.ReceiptSeen || published.RequireSync != j.current.RequireSync || published.State != j.current.State || published.Endpoint != j.current.Endpoint ||
		!bytes.Equal(published.Body, j.current.Body) || (syncDirectory && j.syncDir() != nil) {
		j.frozen = true
		return "", ErrJournal
	}
	if syncedIdle != nil {
		j.metrics.dirReused.Add(1)
	}
	return published.State, nil
}

// Settle finishes a change whose answer was lost, by its receipt or by sending
// the same request again. The server applies it once, at the same revision only.
func (c *Client) Settle(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	j := c.journal
	if j == nil || j.window != nil {
		return nil // the metadata window keeps its own confirmed record
	}
	unproven := j.durable && c.holdFault.Load()
	if j.current.State == "idle" && !unproven {
		return nil
	}
	if _, err := c.verifiedState(); err != nil {
		return err
	}
	if unproven {
		if _, err := c.proveHold(ctx, j.directory.Name()); err != nil {
			if errors.Is(err, ErrUnreachable) {
				return errors.Join(ErrPending, err)
			}
			return err
		}
	}
	return c.reconcile(ctx, true)
}

func (c *Client) reconcile(ctx context.Context, replay bool) error {
	j := c.journal
	if j.durable && (!j.authorized || !c.Held()) {
		return ErrJournal
	}
	switch j.current.State {
	case "conflict":
		return ErrConflict
	case "pending":
		var m drive.Mutation
		if json.Unmarshal(j.current.Body, &m) != nil {
			return ErrJournal
		}
		var receipt drive.Receipt
		err := c.request(ctx, "GET", "mutations/"+m.ID, nil, &receipt)
		if err == nil {
			return c.resolve(ctx, m, receipt)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return ErrPending
		}
		// Never resubmit an operation already observed as published. Even a
		// reset server claiming the old base revision cannot authorize replay.
		if j.current.ReceiptSeen {
			return c.conflict()
		}
		revision, err := c.Revision(ctx)
		if err != nil {
			return ErrPending
		}
		if revision != m.ExpectedRevision {
			// The original request might have landed between lookup and status.
			var late drive.Receipt
			err = c.request(ctx, "GET", "mutations/"+m.ID, nil, &late)
			if err == nil {
				return c.resolve(ctx, m, late)
			}
			if !errors.Is(err, os.ErrNotExist) {
				return ErrPending
			}
			return c.conflict()
		}
		if !replay {
			return ErrPending
		}
		return c.submit(ctx, m, true, nil, nil)
	}
	return nil
}

func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.http.CloseIdleConnections()
	if c.journal == nil {
		return nil
	}
	if c.journal.durable {
		c.held = false
	}
	err := c.journal.directory.Close()
	c.journal = nil
	return err
}

func (c *Client) conflict() error {
	next := c.journal.current
	next.State = "conflict"
	return errors.Join(ErrConflict, c.journal.publish(next))
}

func (c *Client) resolve(ctx context.Context, m drive.Mutation, receipt drive.Receipt) error {
	if receipt.ID != m.ID || receipt.Revision != m.ExpectedRevision+1 ||
		receipt.Digest != fmt.Sprintf("%x", sha256.Sum256(c.journal.current.Body)) {
		return errors.Join(ErrUpstream, c.conflict())
	}
	if c.journal.current.RequireSync {
		if state, err := c.verifiedState(); err != nil || state != "pending" {
			return ErrJournal
		}
		if !c.journal.current.ReceiptSeen {
			next := c.journal.current
			next.ReceiptSeen = true
			if err := c.journal.publish(next); err != nil {
				return errors.Join(ErrJournal, err)
			}
		}
		if err := c.syncRevision(ctx, receipt.Revision); err != nil {
			if errors.Is(err, ErrConflict) {
				// A newer barrier cannot prove this exact receipt was synced.
				// A stale response alone cannot establish the direction of change.
				revision, probeErr := c.Revision(ctx)
				if probeErr != nil || revision <= receipt.Revision {
					return errors.Join(ErrPending, ErrUpstream)
				}
				if state, checkErr := c.verifiedState(); checkErr != nil || state != "pending" {
					return ErrJournal
				}
				return c.conflict()
			}
			return errors.Join(ErrPending, err)
		}
		if state, err := c.verifiedState(); err != nil || state != "pending" {
			return ErrJournal
		}
	}
	return c.journal.publish(record{Workspace: c.workspace, State: "idle"})
}

func (c *Client) submit(ctx context.Context, m drive.Mutation, replay bool, post *drive.Entry, posts *[]drive.Entry) error {
	var reply struct {
		drive.Receipt
		Post     json.RawMessage `json:"post"`
		Posts    json.RawMessage `json:"posts"`
		Parent   json.RawMessage
		Capacity json.RawMessage
	}
	route := "mutations"
	if (post != nil || posts != nil) && !replay {
		route += "?post=1"
	}
	j := c.journal
	// Stable writes publish a receipt marker first. Replays may already
	// have a checked staging file from an ambiguous first attempt.
	var staged chan stagedIdle
	if !replay && !j.current.RequireSync {
		staged = make(chan stagedIdle, 1)
		go func() { staged <- j.stageIdle(c.workspace) }()
	}
	sending := ctx
	if replay {
		sending = context.WithValue(ctx, acceptedKey{}, true)
	}
	err := c.request(sending, "POST", route, c.journal.current.Body, &reply)
	if staged != nil {
		start := time.Now()
		candidate := <-staged
		j.metrics.waitNS.Add(uint64(time.Since(start)))
		if candidate.err != nil {
			j.frozen = true
			return errors.Join(ErrJournal, ErrPending, candidate.err)
		}
		j.staged = &candidate
	}
	if err == nil {
		if err := c.resolve(ctx, m, reply.Receipt); err != nil {
			return err
		}
		if posts != nil && !replay && c.Held() {
			*posts = decodeSmallPosts(reply.Posts, m, reply.Receipt)
		}
		if post != nil && !replay {
			*post = decodePost(reply.Post, m, reply.Receipt)
			if c.held {
				c.acceptHeldPost(*post, reply.Parent, reply.Capacity)
			}
		}
		return nil
	}
	if c.retryStale && !replay && errors.Is(err, ErrStale) {
		// One attempt with a new ID. Go repeats a POST only if none of it was sent.
		return errors.Join(err, c.journal.publish(record{Workspace: c.workspace, State: "idle"}))
	}
	if errors.Is(err, ErrConflict) {
		return c.conflict()
	}
	// A definite validation failure of this exact POST has no receipt.
	if replay && errors.Is(err, errRefused) {
		return errors.Join(ErrPending, err)
	}
	if errors.Is(err, errRejected) || errors.Is(err, errRefused) {
		// A later rejection cannot prove what happened to the first attempt.
		if replay {
			return c.conflict()
		}
		return errors.Join(err, c.journal.publish(record{Workspace: c.workspace, State: "idle"}))
	}
	var receipt drive.Receipt
	if c.request(ctx, "GET", "mutations/"+m.ID, nil, &receipt) != nil {
		return errors.Join(ErrPending, err)
	}
	return c.resolve(ctx, m, receipt)
}

// PendingID identifies a specific decision without exposing the payload.
func PendingID(root, workspace string) (string, string, error) {
	r, err := readRecord(root, workspace)
	if err != nil || (r.State != "pending" && r.State != "conflict") {
		return r.State, "", err
	}
	var m drive.Mutation
	err = json.Unmarshal(r.Body, &m)
	return r.State, m.ID, err
}

// RetryID checks the confirmation against the locked record before sending.
func (c *Client) RetryID(ctx context.Context, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	state, err := c.verifiedState()
	if err != nil {
		return err
	}
	var m drive.Mutation
	if state == "conflict" {
		return ErrConflict
	}
	if state != "pending" || json.Unmarshal(c.journal.current.Body, &m) != nil || id == "" || m.ID != id {
		return ErrPending
	}
	return c.reconcile(ctx, true)
}

// CheckRetainedConflict verifies the current workspace independently from a
// disputed receipt. Never acknowledge the operation or change its record.
func (c *Client) CheckRetainedConflict(ctx context.Context, id string) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state, err := c.verifiedState()
	if err != nil {
		return 0, err
	}
	var m drive.Mutation
	if state != "conflict" || json.Unmarshal(c.journal.current.Body, &m) != nil || m.ID != id {
		return 0, ErrConflict
	}
	rev, err := c.Revision(ctx)
	if err != nil {
		return 0, err
	}
	if err = c.syncRevision(ctx, rev); err != nil {
		return 0, err
	}
	if state, err = c.verifiedState(); err != nil || state != "conflict" {
		return 0, ErrJournal
	}
	return rev, nil
}

func validOps(ops []drive.Operation) bool {
	if len(ops) == 1 || metadataGroup(ops) {
		return true
	}
	if len(ops) > 1 && ops[0].Kind == "write" {
		return validSmallWrites(ops)
	}
	if len(ops) != 3 || ops[2].Mode > 0777 || ops[2].Mode&0200 != 0 || len(ops[1].Data) == 0 {
		return false
	}
	expected, _ := json.Marshal(initialOps(ops[2].Path, ops[2].Mode, ops[1].Data))
	actual, _ := json.Marshal(ops)
	return bytes.Equal(expected, actual)
}
