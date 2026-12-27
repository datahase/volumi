package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"path"

	"volumi.local/server/drive"
)

// ApplyWithPost runs the same journal protocol as Apply and ApplyStable.
// A zero entry requests the existing revision-bound stat fallback. Optional
// metadata is never grounds to roll back an already verified receipt.
func (c *Client) ApplyWithPost(ctx context.Context, revision uint64, op drive.Operation, stable bool) (drive.Entry, error) {
	var post drive.Entry
	err := c.apply(ctx, revision, []drive.Operation{op}, stable, &post)
	return post, err
}

// ApplyWriteWithPost can reuse a complete acknowledged payload on a later
// conditional read. The handle's resolved inode is independent of the optional
// post-image. A cache miss never changes the receipt or COMMIT contract.
func (c *Client) ApplyWriteWithPost(ctx context.Context, revision uint64, before drive.Entry, op drive.Operation, stable bool) (drive.Entry, error) {
	post, err := c.ApplyWithPost(ctx, revision, op, stable)
	if err == nil && op.Kind == "write" && op.Offset == 0 && op.Path == before.Path {
		c.rememberFullWrite(revision, before, post, op.Data)
	}
	return post, err
}

func (c *Client) InitializeWithPost(ctx context.Context, revision uint64, e drive.Entry, data []byte, stable bool) (drive.Entry, error) {
	var post drive.Entry
	err := c.initializeCreatedFile(ctx, revision, e, data, stable, &post)
	if err == nil {
		c.rememberFullWrite(revision, e, post, data)
	}
	return post, err
}

func (c *Client) rememberFullWrite(revision uint64, before, post drive.Entry, data []byte) {
	if c.held || before.Kind != "file" || before.Inode < 3 || before.Version == 0 ||
		before.Version > revision || before.Path != post.Path || before.Inode != post.Inode ||
		post.Version != revision+1 || post.Mode&0400 == 0 || post.Links == 0 ||
		len(data) == 0 || len(data) > 1<<20 || post.Size != int64(len(data)) {
		return
	}
	key, ok := keyFor(post, 0, len(data))
	if ok && sha256.Sum256(data) == key.digest {
		c.cache.put(key, data)
	}
}

// Accept only the complete canonical shape emitted by the server. Missing,
// unknown, mistyped and duplicate fields all fall back to stat at the exact
// revision. Never infer file attributes from a receipt alone.
func decodePost(raw json.RawMessage, m drive.Mutation, r drive.Receipt) drive.Entry {
	var e drive.Entry
	if len(m.Ops) == 0 || json.Unmarshal(raw, &e) != nil || e.Path != m.Ops[0].Path ||
		e.Version != r.Revision || e.Inode < 2 || e.Links <= 0 || e.Size < 0 || e.Size > drive.MaxFile ||
		(e.Kind != "file" && e.Kind != "dir" && e.Kind != "symlink") ||
		e.Mode > 07777 || e.Xattrs == nil || (len(e.CreateVerifier) != 0 && (e.Kind != "file" || len(e.CreateVerifier) != 8)) {
		return drive.Entry{}
	}
	encoded, err := json.Marshal(e)
	if err != nil || !bytes.Equal(raw, encoded) {
		return drive.Entry{}
	}
	return e
}

func (c *Client) acceptHeldPost(post drive.Entry, parent, capacity json.RawMessage) {
	c.postParent, c.postCapacity = drive.Entry{}, drive.Status{}
	var e drive.Entry
	var st drive.Status
	if post.Inode < 2 || json.Unmarshal(parent, &e) != nil || json.Unmarshal(capacity, &st) != nil {
		return
	}
	ep, _ := json.Marshal(e)
	sp, _ := json.Marshal(st)
	if !bytes.Equal(parent, ep) || !bytes.Equal(capacity, sp) || e.Path != path.Dir(post.Path) || e.Kind != "dir" || e.Inode < 2 || e.Version > post.Version || st.Revision != post.Version || st.Quota <= 0 || st.Used < 0 || st.Used > st.Quota {
		return
	}
	c.postParent, c.postCapacity = e, st
}
