package nfs3

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// A client may ask for the end of a file, or for a hole behind it, while the
// file's last chunk is not on this Mac. Neither needs that chunk.
func TestWorksetReadPastColdData(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0700)
	store, err := drive.CreateJournal(filepath.Join(dir, "store"), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var down atomic.Bool
	api := httptest.NewServer(heldStore(store, &down))
	defer api.Close()
	open := func() *bridge.WorkingSet {
		set, err := bridge.OpenWorkingSet(ctx, api.URL, "synthetic", strings.Repeat("ab", 32), filepath.Join(dir, "journal"))
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	set := open()
	if _, err = set.StageSave(bridge.LocalEdit{Path: "/f", Create: true, Data: make([]byte, 100)}); err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(set.WaitVerified(ctx, set.Staged()), set.Close()); err != nil {
		t.Fatal(err)
	}
	set = open() // only listed now
	defer set.Close()
	down.Store(true)
	b, _, err := NewWorksetBackend(set)
	if err != nil {
		t.Fatal(err)
	}
	e, err := set.Stat("/f")
	if err != nil {
		t.Fatal(err)
	}
	h := b.handle(e.Inode)
	out, code := b.Do(ctx, Request{Proc: 6, Handle: h, Offset: 100, Count: 10})
	if code != 0 || len(out.Data) != 0 || !out.EOF {
		t.Fatal("read at the end: ", code, out.Data)
	}
	if _, code = b.Do(ctx, Request{Proc: 7, Handle: h, Offset: 4 << 20, Count: 1, Data: []byte("x")}); code != 0 {
		t.Fatal(code)
	}
	out, code = b.Do(ctx, Request{Proc: 6, Handle: h, Offset: 2 << 20, Count: 10})
	if code != 0 || !bytes.Equal(out.Data, make([]byte, 10)) {
		t.Fatal("read in the hole: ", code, out.Data)
	}
	if _, code = b.Do(ctx, Request{Proc: 6, Handle: h, Offset: 90, Count: 10}); code != jukebox {
		t.Fatal("cold bytes were invented: ", code)
	}
}

// A write that was refused must not show up later. What was accepted before it
// stays until the client commits it.
func TestWorksetRefusedWrite(t *testing.T) {
	ctx, set, _, _, _ := deferredFixture(t)
	b, root, err := NewWorksetBackend(set)
	if err != nil {
		t.Fatal(err)
	}
	f, code := b.Do(ctx, Request{Proc: 8, Handle: root, Name: "f"})
	if code != 0 {
		t.Fatal(code)
	}
	write := func(off, stable uint32, data []byte) uint32 {
		_, code := b.Do(ctx, Request{Proc: 7, Handle: f.Handle, Offset: uint64(off), Stability: stable, Count: uint32(len(data)), Data: data})
		return code
	}
	if code = write(0, 0, []byte("kept")); code != 0 {
		t.Fatal(code)
	}
	set.Close() // every save fails from here
	if code = write(0, 2, []byte("refused")); code != 5 || b.Unsaved() != 4 {
		t.Fatal("stable: ", code, b.Unsaved())
	}
	for _, c := range []struct {
		stable uint32
		data   []byte
	}{{2, []byte("refused")}, {0, []byte("refused")}} {
		if code = write(4, c.stable, c.data); code != 5 || b.Unsaved() != 4 {
			t.Fatal(c.stable, " code ", code, " buffered ", b.Unsaved())
		}
	}
	if u := b.unstable[f.Entry.Inode]; u == nil || string(u.extents[0].data) != "kept" {
		t.Fatal("an accepted write was dropped")
	}
	// macOS tells the program that this succeeded, after any error but "later".
	if _, code := b.Do(ctx, Request{Proc: 21, Handle: f.Handle}); code != jukebox {
		t.Fatal("commit ", code)
	}
}

// Several names of one file are one identity but several directory entries.
func TestDirectoryPagesHardLinks(t *testing.T) {
	const links = 700 // more than the cookie can tell apart by itself
	var entries []drive.Entry
	for i := range links {
		entries = append(entries, drive.Entry{Path: fmt.Sprintf("/link-%03d", i), Inode: 1<<53 | 7, Kind: "file", Links: links})
	}
	entries = append(entries, drive.Entry{Path: "/last", Inode: 1<<53 | 8, Kind: "file", Links: 1})
	s := Service{}
	names := map[string]int{}
	q, verifier := Request{Handle: []byte("h"), Count: 512}, make([]byte, 8)
	for page := 0; ; page++ {
		if page > links {
			t.Fatal("endless listing")
		}
		now := entries
		if page > 0 { // removed after it was listed, as rm does
			now = nil
			for _, e := range entries {
				if names[e.Path[1:]] == 0 {
					now = append(now, e)
				}
			}
		}
		r := reader3{b: s.directory(q, Result{Entry: drive.Entry{Path: "/", Inode: 1, Kind: "dir", Mode: 0700, Links: 2}, Entries: append([]drive.Entry(nil), now...), ByInode: true}, verifier)}
		if status := r.word(); status != 0 {
			t.Fatal("status ", status)
		}
		if r.boolean() {
			r.take(84)
		}
		verifier = bytes.Clone(r.take(8))
		for r.boolean() {
			r.hyper()
			names[string(r.opaque(255))]++
			q.Offset = r.hyper()
		}
		if r.boolean() {
			break
		}
	}
	for _, e := range entries {
		if names[e.Path[1:]] != 1 {
			t.Fatal("lost or repeated ", e.Path, names[e.Path[1:]])
		}
	}
	// No cookie, however large, starts the listing again.
	q.Offset = 1<<64 - 1
	r := reader3{b: s.directory(q, Result{Entry: drive.Entry{Path: "/", Inode: 1, Kind: "dir", Mode: 0700, Links: 2}, Entries: entries, ByInode: true}, verifier)}
	r.word()
	if r.boolean() {
		r.take(84)
	}
	r.take(8)
	if r.boolean() {
		t.Fatal("the listing began again")
	}
}

func TestAccessDelete(t *testing.T) {
	ctx, _, rpc, _, root := deferredFixture(t)
	var args writer3
	args.opaque(root)
	args.word(63)
	reply := rpc.call(ctx, 4, args)
	if got := binary.BigEndian.Uint32(reply[len(reply)-4:]); got != 1|2|4|8|16 {
		t.Fatal("access ", got)
	}
}
