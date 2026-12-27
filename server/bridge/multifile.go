package bridge

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path"
	"strings"
	"unicode/utf8"

	"volumi.local/server/drive"
)

const (
	SmallWriteFiles = 16
	SmallWriteItem  = 32 << 10
	SmallWriteTotal = 64 << 10
)

// The dispatcher has checked a distinct, single-link inode for every path
// under its current hold. The server checks revision and permissions again.
// One exact request, digest, receipt and journal outcome for all members.
// COMMIT remains a separate barrier for each file.
func (c *Client) ApplySmallWrites(ctx context.Context, rev uint64, ops []drive.Operation) ([]drive.Entry, error) {
	if !c.Held() || !validSmallWrites(ops) {
		return nil, os.ErrInvalid
	}
	var posts []drive.Entry
	err := c.applyProjected(ctx, rev, ops, false, nil, &posts)
	return posts, err
}

func validSmallWrites(ops []drive.Operation) bool {
	if len(ops) < 2 || len(ops) > SmallWriteFiles {
		return false
	}
	seen := make(map[string]bool, len(ops))
	total := 0
	for _, op := range ops {
		p := op.Path
		if op.Kind != "write" || len(op.Data) == 0 || len(op.Data) > SmallWriteItem ||
			op.Offset < 0 || op.Offset > drive.MaxFile-int64(len(op.Data)) ||
			op.To != "" || op.Target != "" || op.Key != "" || op.Size != 0 || op.Mode != 0 ||
			op.SetMode != nil || op.AccessedNs != nil || op.SetMtime != nil || op.ModifiedNs != 0 || op.CreateVerifier != nil ||
			seen[p] || p == "/" || len(p) > 4096 || !utf8.ValidString(p) || !path.IsAbs(p) ||
			path.Clean(p) != p || strings.ContainsRune(p, 0) {
			return false
		}
		for _, part := range strings.Split(p, "/") {
			if len(part) > 255 {
				return false
			}
		}
		total += len(op.Data)
		if total > SmallWriteTotal {
			return false
		}
		seen[p] = true
	}
	return true
}

// An incomplete or contradictory projection is a cache miss, never a
// rejection of an already verified receipt. Ensure canonical leaf fields.
func decodeSmallPosts(raw []byte, m drive.Mutation, r drive.Receipt) []drive.Entry {
	var posts []drive.Entry
	if len(raw) > 256<<10 || json.Unmarshal(raw, &posts) != nil || len(posts) != len(m.Ops) {
		return nil
	}
	canonical, err := json.Marshal(posts)
	if err != nil || !bytes.Equal(raw, canonical) {
		return nil
	}
	seen := make(map[uint64]bool, len(posts))
	for i, e := range posts {
		op := m.Ops[i]
		if op.Kind != "write" || e.Path != op.Path || e.Inode < 2 || seen[e.Inode] || e.Kind != "file" || e.Links != 1 ||
			e.Mode > 07777 || e.Mode&0200 == 0 || e.Size < op.Offset+int64(len(op.Data)) || e.Size > drive.MaxFile ||
			e.Version != r.Revision || e.Xattrs != nil || e.Target != "" || len(e.Hash) != 64 ||
			(len(e.CreateVerifier) != 0 && len(e.CreateVerifier) != 8) {
			return nil
		}
		if _, err := hex.DecodeString(e.Hash); err != nil || e.Hash != strings.ToLower(e.Hash) {
			return nil
		}
		seen[e.Inode] = true
	}
	return posts
}
