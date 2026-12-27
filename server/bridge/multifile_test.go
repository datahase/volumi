package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"volumi.local/server/drive"
)

func TestSmallWritesJournalScope(t *testing.T) {
	a := drive.Operation{Kind: "write", Path: "/a", Data: []byte("hello")}
	b := drive.Operation{Kind: "write", Path: "/d/b", Data: []byte{0}, Offset: drive.MaxFile - 1}
	good := []drive.Operation{a, b}
	if !validOps(good) || !validSmallWrites(good) {
		t.Fatal("valid pair")
	}
	c, err := New("http://127.0.0.1:1", "fixture", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.ApplySmallWrites(context.Background(), 1, good); !errors.Is(err, os.ErrInvalid) {
		t.Fatal("unheld", err)
	}
	for _, bad := range []func(*drive.Operation){
		func(o *drive.Operation) { o.Kind = "truncate" },
		func(o *drive.Operation) { o.Path = "/a" },
		func(o *drive.Operation) { o.Path = "/" },
		func(o *drive.Operation) { o.Path = "/a/../b" },
		func(o *drive.Operation) { o.Path = "/" + strings.Repeat("a", 256) },
		func(o *drive.Operation) { o.Offset = -1 },
		func(o *drive.Operation) { o.Offset++ },
		func(o *drive.Operation) { o.Size = 1 },
		func(o *drive.Operation) { o.SetMtime = new(int64) },
		func(o *drive.Operation) { o.SetMode = new(uint32) },
		func(o *drive.Operation) { o.Data = nil },
		func(o *drive.Operation) { o.Data = make([]byte, SmallWriteItem+1); o.Offset = 0 },
	} {
		changed := b
		bad(&changed)
		if validOps([]drive.Operation{a, changed}) {
			t.Fatal("accepted malformed mutation", changed.Kind, changed.Path)
		}
	}
	for _, n := range []int{16, 17} {
		ops := make([]drive.Operation, n)
		for i := range ops {
			ops[i] = drive.Operation{Path: "/" + string(rune('a'+i)), Kind: "write", Data: []byte("x")}
		}
		if validOps(ops) != (n == 16) {
			t.Fatal("bad limit", n)
		}
	}
	huge := make([]byte, SmallWriteItem)
	if validOps([]drive.Operation{a, {Kind: "write", Path: "/c", Data: huge}, {Kind: "write", Path: "/d", Data: huge}}) {
		t.Fatal("bad aggregate limit")
	}
	root := privatePath(t)
	j, err := openJournal(root, "fixture", "http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	defer j.directory.Close()
	body, err := json.Marshal(drive.Mutation{ID: strings.Repeat("0", 32), ExpectedRevision: 1, Ops: good})
	if err != nil {
		t.Fatal(err)
	}
	for i, test := range []struct {
		raw    []byte
		stable bool
	}{{body, false}, {body, true}, {append([]byte(" "), body...), false}, {append([]byte(`{"extra":1,`), body[1:]...), false}} {
		if err := j.publish(record{Workspace: "fixture", State: "pending", Body: test.raw, RequireSync: test.stable}); err != nil {
			t.Fatal(err)
		}
		_, err := readRecord(root, "fixture")
		if i == 0 && err != nil || i > 0 && !errors.Is(err, ErrJournal) {
			t.Fatal(i, err)
		}
	}
}

func TestSmallPostProjection(t *testing.T) {
	m := drive.Mutation{Ops: []drive.Operation{{Kind: "write", Path: "/a", Data: []byte("a")}, {Kind: "write", Path: "/b", Data: []byte("b")}}}
	r := drive.Receipt{Revision: 2}
	e := drive.Entry{Path: "/a", Kind: "file", Inode: 3, Links: 1, Mode: 0600, Size: 1, Version: 2, Hash: strings.Repeat("a", 64)}
	other := e
	other.Inode, other.Path = 4, "/b"
	raw, err := json.Marshal([]drive.Entry{e, other})
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeSmallPosts(raw, m, r); len(got) != 2 || got[0].Inode != 3 || got[1].Path != "/b" {
		t.Fatal("dropped projection")
	}
	for _, change := range [][2]string{
		{`"inode":4`, `"inode":3`}, {`"version":2`, `"version":3`}, {`"path":"/a"`, `"path":"/b"`},
		{`"size":1`, `"size":0`}, {`"links":1`, `"links":2`}, {`"xattrs":null`, `"xattrs":{}`},
		{strings.Repeat("a", 64), strings.Repeat("g", 64)},
		{`"mode":384`, `"mode":384,"mode":384`}, {`"mode":384`, `"mode":256`},
	} {
		bad := bytes.Replace(raw, []byte(change[0]), []byte(change[1]), 1)
		if bytes.Equal(bad, raw) || decodeSmallPosts(bad, m, r) != nil {
			t.Fatal(change)
		}
	}
	if decodeSmallPosts(nil, m, r) != nil || decodeSmallPosts([]byte("[]"), m, r) != nil {
		t.Fatal("incomplete")
	}
}
