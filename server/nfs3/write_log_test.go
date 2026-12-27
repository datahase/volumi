package nfs3

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

func loggedSet(t *testing.T) (*WorksetBackend, *WriteLog, func(uint32, Request) Result) {
	t.Helper()
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	os.Chmod(dir, 0700)
	store, err := drive.CreateJournal(filepath.Join(dir, "store"), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	var down atomic.Bool
	api := httptest.NewServer(heldStore(store, &down))
	set, err := bridge.OpenWorkingSet(context.Background(), api.URL, "synthetic", strings.Repeat("ab", 32), filepath.Join(dir, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { set.Close(); api.Close(); store.Close() })
	b := NewDetachedBackend([32]byte{1})
	l, err := CreateWriteLog(filepath.Join(dir, "writes"), [32]byte{1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.EnableWriteLog(l); err != nil {
		t.Fatal(err)
	}
	b.Attach(set)
	return b, l, func(want uint32, r Request) Result {
		t.Helper()
		r.Count = max(r.Count, uint32(len(r.Data)))
		out, code := b.Do(context.Background(), r)
		if code != want {
			t.Fatalf("proc %d status %d want %d", r.Proc, code, want)
		}
		return out
	}
}

// A mark counts only while the journal has its generation. One that does not
// count must stay so when the generation is used again.
func TestWriteLogMarks(t *testing.T) {
	name := filepath.Join(t.TempDir(), "log")
	l, err := CreateWriteLog(name, [32]byte{1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	l.write(5, 0, 1, []byte("five"))
	l.write(6, 0, 1, []byte("six"))
	l.mark(5, 7)
	l.mark(6, 8)
	l.write(5, 9, 2, []byte("later"))
	for _, tip := range []uint64{7, 100} {
		l.Close()
		if l, err = OpenWriteLog(name, [32]byte{1}, tip); err != nil {
			t.Fatal(err)
		}
		b := NewDetachedBackend([32]byte{1})
		if err = b.EnableWriteLog(l); err != nil {
			t.Fatal(err)
		}
		five, six := b.unstable[5], b.unstable[6]
		if five == nil || len(five.extents) != 1 || five.extents[0].off != 9 || five.mtime != 2 || six == nil || string(six.extents[0].data) != "six" {
			t.Fatal(tip, five, six)
		}
	}
}

// Once a log cannot take a write, the write goes to the journal at once. A
// mark that cannot be written fails the call, and never the bytes.
func TestWriteLogUnwritable(t *testing.T) {
	b, l, do := loggedSet(t)
	f := do(0, Request{Proc: 8, Handle: b.Root(), Name: "f", Unchecked: true})
	if out := do(0, Request{Proc: 7, Handle: f.Handle, Data: []byte("first ")}); out.Synced || l.empty() {
		t.Fatal("not an unstable write")
	}
	good := l.file
	l.file, _ = os.Open(good.Name()) // read only
	do(5, Request{Proc: 7, Handle: f.Handle, Offset: 6, Data: []byte("second")})
	size := uint64(3)
	do(5, Request{Proc: 2, Handle: f.Handle, Size: &size})
	if out := do(0, Request{Proc: 6, Handle: f.Handle, Count: 99}); string(out.Data) != "first " {
		t.Fatalf("%q", out.Data)
	}
	l.file.Close()
	l.file = good
	do(0, Request{Proc: 21, Handle: f.Handle})
	if do(0, Request{Proc: 1, Handle: f.Handle}).Entry.Size != 6 || len(b.unstable) != 0 {
		t.Fatal("still unstable")
	}
	do(0, Request{Proc: 7, Handle: f.Handle, Data: []byte("F"), Stability: 2})
	if !l.empty() {
		t.Fatal("kept what the journal has")
	}
	l.file, _ = os.Open(good.Name()) // nothing in it, so nothing to mark
	if out := do(0, Request{Proc: 7, Handle: f.Handle, Offset: 6, Data: []byte("second")}); !out.Synced {
		t.Fatal("answered as unstable without a copy")
	}
}

// Constant writing with files that never settle keeps the log within bounds.
func TestWriteLogBounded(t *testing.T) {
	b, l, do := loggedSet(t)
	a := do(0, Request{Proc: 8, Handle: b.Root(), Name: "a", Unchecked: true})
	c := do(0, Request{Proc: 8, Handle: b.Root(), Name: "c", Unchecked: true})
	do(0, Request{Proc: 7, Handle: a.Handle, Data: []byte("waits")})
	l.end = maxWriteLog + 1 // as if much had been written
	do(0, Request{Proc: 7, Handle: c.Handle, Data: []byte("next")})
	if l.end > 1000 || b.unstable[a.Entry.Inode] != nil || len(b.unstable) != 1 {
		t.Fatal(l.end, len(b.unstable))
	}
}
