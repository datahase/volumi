// Package drive implements Volumi's single-owner, revisioned workspace.
// All client paths are virtual. The backing directory contains only reserved
// metadata files and immutable blobs named by the server's content digests.
package drive

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path"
	"strings"
	"unicode/utf8"
)

const (
	MaxRange    = 4 << 20
	MaxFile     = 128 << 20
	maxRequest  = 8 << 20
	maxCatalog  = 128 << 20
	maxNodes    = 131072
	maxReceipts = 65536
)

type Entry struct {
	AccessedNs     *int64            `json:"accessedNs,omitempty"`
	CreateVerifier []byte            `json:"createVerifier,omitempty"`
	Path           string            `json:"path"`
	Inode          uint64            `json:"inode"`
	Kind           string            `json:"kind"`
	Mode           uint32            `json:"mode"`
	Size           int64             `json:"size"`
	Version        uint64            `json:"version"`
	Links          int               `json:"links"`
	ChangedNs      int64             `json:"changedNs,omitempty"`
	ModifiedNs     int64             `json:"modifiedNs"`
	Target         string            `json:"target"`
	Hash           string            `json:"hash"`
	Xattrs         map[string][]byte `json:"xattrs"`
}

type List struct {
	Revision uint64  `json:"revision"`
	Entries  []Entry `json:"entries"`
}

type Status struct {
	Revision uint64 `json:"revision"`
	Used     int64  `json:"used"`
	Quota    int64  `json:"quota"`
}

type Range struct {
	Data    []byte `json:"data"`
	Hash    string `json:"hash"`
	Version uint64 `json:"version"`
	EOF     bool   `json:"eof"`
}

type Mutation struct {
	ID               string      `json:"id"`
	ExpectedRevision uint64      `json:"expectedRevision"`
	Ops              []Operation `json:"ops"`
}

type Operation struct {
	AccessedNs *int64  `json:"accessedNs,omitempty"`
	SetMtime   *int64  `json:"setMtime,omitempty"`
	SetMode    *uint32 `json:"setMode,omitempty"`

	CreateVerifier []byte `json:"createVerifier,omitempty"`
	Kind           string `json:"kind"`
	Path           string `json:"path"`
	To             string `json:"to,omitempty"`
	Target         string `json:"target,omitempty"`
	Key            string `json:"key,omitempty"`
	Data           []byte `json:"data,omitempty"`
	Offset         int64  `json:"offset,omitempty"`
	Size           int64  `json:"size,omitempty"`
	Mode           uint32 `json:"mode,omitempty"`
	ModifiedNs     int64  `json:"modifiedNs,omitempty"`
	fresh          bool   // a rename that never replaces, for Trash only
}

type Receipt struct {
	Revision uint64 `json:"revision"`
	Digest   string `json:"digest"`
	ID       string `json:"id"`
}

type problem string

func (e problem) Error() string { return string(e) }

const (
	invalid   problem = "EINVAL"
	missing   problem = "ENOENT"
	exists    problem = "EEXIST"
	notDir    problem = "ENOTDIR"
	isDir     problem = "EISDIR"
	nonempty  problem = "ENOTEMPTY"
	stale     problem = "ESTALE"
	reused    problem = "EIDREUSE"
	full      problem = "ENOSPC"
	tooBig    problem = "EFBIG"
	forbidden problem = "EPERM"
	denied    problem = "EACCES"
	uncertain problem = "EUNCERTAIN"
)

var corrupt = errors.New("invalid Volumi storage")

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validHash(hash string) bool {
	if len(hash) != sha256.Size*2 || strings.ToLower(hash) != hash {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

func validPath(p string) bool {
	if !path.IsAbs(p) || len(p) > 4096 || !utf8.ValidString(p) || strings.ContainsRune(p, 0) || path.Clean(p) != p {
		return false
	}
	for _, component := range strings.Split(p, "/") {
		if len(component) > 255 {
			return false
		}
	}
	return true
}

func validID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

type Lookup struct {
	Parent Entry  `json:"parent"`
	Found  bool   `json:"found"`
	Child  *Entry `json:"child"`
}
