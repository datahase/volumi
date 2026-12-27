package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path"
	"strings"
	"syscall"
	"unicode/utf8"

	"volumi.local/server/drive"
)

// One durable intent. The in-memory receipt is a replacement permission,
// never a substitute for checking the server on restart.
type metadataWindow struct {
	confirmed *drive.Receipt
	reserve   func(*os.File) error
}

func metadataReserve(dir *os.File) error {
	var st syscall.Statfs_t
	if err := syscall.Fstatfs(int(dir.Fd()), &st); err != nil {
		return err
	}
	if st.Bsize <= 0 || st.Bavail <= 0 || uint64(st.Bavail) <= ((12<<30)+(32<<20))/uint64(st.Bsize) {
		return syscall.ENOSPC
	}
	return nil
}

func (c *Client) EnableMetadataWindow() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	j := c.journal
	if j == nil || !j.durable || !j.authorized || !c.Held() || j.window != nil {
		return ErrJournal
	}
	if state, err := c.verifiedState(); err != nil || state != "idle" {
		return ErrJournal
	}
	t, err := c.loadTicket(j.directory.Name())
	if err != nil || t.phase != holdActive || hex.EncodeToString(c.ticketMAC(t, 0)) != c.hold {
		return ErrJournal
	}
	j.window = &metadataWindow{reserve: metadataReserve}
	return nil
}

func (c *Client) checkConfirmed() error {
	j := c.journal
	receipt := j.window.confirmed
	var m drive.Mutation
	if state, err := c.checkRecord(false); err != nil || state != "pending" || !c.Held() || j.current.RequireSync || json.Unmarshal(j.current.Body, &m) != nil || !matchesMetadata(m, j.current.Body, *receipt) {
		j.frozen = true
		return ErrJournal
	}
	return nil
}

func (c *Client) flushConfirmed() error {
	j := c.journal
	if j == nil || j.window == nil || j.window.confirmed == nil {
		return nil
	}
	if err := c.checkConfirmed(); err != nil {
		return err
	}
	return j.publish(record{Workspace: c.workspace, State: "idle"})
}

func matchesMetadata(m drive.Mutation, body []byte, r drive.Receipt) bool {
	sum := sha256.Sum256(body)
	return r.ID == m.ID && r.Revision != 0 && r.Revision == m.ExpectedRevision+1 && r.Digest == hex.EncodeToString(sum[:])
}

// Only independent exclusive creates with the same parent can share a
// transaction. Never combine a dependent SETATTR with a speculative CREATE.
func metadataGroup(ops []drive.Operation) bool {
	if len(ops) < 2 || len(ops) > 16 {
		return false
	}
	seen := map[string]bool{}
	for _, op := range ops {
		p := op.Path
		if !utf8.ValidString(p) || !path.IsAbs(p) || p == "/" || path.Clean(p) != p || strings.ContainsRune(p, 0) || path.Dir(p) != path.Dir(ops[0].Path) || seen[p] || len(op.CreateVerifier) != 8 {
			return false
		}
		seen[p] = true
		want, _ := json.Marshal(drive.Operation{Kind: "create", Path: p, Mode: 0600, CreateVerifier: op.CreateVerifier})
		got, _ := json.Marshal(op)
		if !bytes.Equal(want, got) {
			return false
		}
	}
	return true
}

// ExclusivePosts returns exact attributes for every member at the committed
// revision. Older peers may send only the receipt, so allow a fenced lookup.
func (c *Client) ExclusivePosts(ctx context.Context, rev uint64, ops []drive.Operation) ([]drive.Entry, error) {
	if !metadataGroup(ops) {
		return nil, os.ErrInvalid
	}
	var posts []drive.Entry
	err := c.applyProjected(ctx, rev, ops, false, nil, &posts)
	return posts, err
}
func (c *Client) submitMetadata(ctx context.Context, m drive.Mutation, post *drive.Entry, posts *[]drive.Entry) error {
	j := c.journal
	route := "mutations"
	if post != nil || posts != nil {
		route += "?post=1"
	}
	var raw json.RawMessage
	if err := c.request(ctx, "POST", route, j.current.Body, &raw); err != nil {
		if errors.Is(err, ErrConflict) {
			return c.conflict()
		}
		if errors.Is(err, errRejected) {
			return errors.Join(err, j.publish(record{Workspace: c.workspace, State: "idle"}))
		}
		return errors.Join(ErrPending, err)
	}
	var reply struct {
		drive.Receipt
		Posts    []drive.Entry   `json:"posts,omitempty"`
		Post     json.RawMessage `json:"post,omitempty"`
		Parent   json.RawMessage `json:"parent,omitempty"`
		Capacity json.RawMessage `json:"capacity,omitempty"`
	}
	err := json.Unmarshal(raw, &reply)
	canonical, encErr := json.Marshal(reply)
	if err != nil || encErr != nil || !bytes.Equal(raw, canonical) || !matchesMetadata(m, j.current.Body, reply.Receipt) || !c.Held() {
		c.holdFault.Store(true)
		return errors.Join(ErrPending, ErrUpstream)
	}
	if state, err := c.checkRecord(false); err != nil || state != "pending" {
		return ErrJournal
	}
	if posts != nil {
		if !validExclusivePosts(reply.Posts, m, reply.Revision) {
			recovered := make([]drive.Entry, len(m.Ops))
			for i, op := range m.Ops {
				entry, err := c.StatAtRevision(ctx, op.Path, reply.Revision)
				if err != nil {
					return errors.Join(ErrPending, err)
				}
				recovered[i] = entry
			}
			if !validExclusivePosts(recovered, m, reply.Revision) {
				c.holdFault.Store(true)
				return errors.Join(ErrPending, ErrUpstream)
			}
			reply.Posts = recovered
		}
		*posts = reply.Posts
	}
	j.window.confirmed = &reply.Receipt
	if post != nil {
		*post = decodePost(reply.Post, m, reply.Receipt)
		c.acceptHeldPost(*post, reply.Parent, reply.Capacity)
	}
	return nil
}

func (c *Client) MetadataIdle() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.journal == nil || c.journal.window == nil || !c.Held() {
		return false
	}
	s, err := c.verifiedState()
	return err == nil && s == "idle"
}

func validExclusivePosts(posts []drive.Entry, m drive.Mutation, revision uint64) bool {
	if len(posts) != len(m.Ops) {
		return false
	}
	seen := map[uint64]bool{}
	for i, e := range posts {
		op := m.Ops[i]
		if e.Path != op.Path || e.Version != revision || e.Kind != "file" || e.Size != 0 || e.Links != 1 || e.Inode < 2 || seen[e.Inode] || e.Mode != 0600 || !bytes.Equal(e.CreateVerifier, op.CreateVerifier) {
			return false
		}
		seen[e.Inode] = true
	}
	return true
}
