package nfs3

import (
	"bytes"
	"testing"
	"time"

	"volumi.local/server/bridge"
)

// macOS may never send a COMMIT for what a program wrote. Those bytes still
// have to reach the server, and until then they are counted.
func TestWorksetSavesIdleWrites(t *testing.T) {
	r := newWorksetRig(t, 1<<30, time.Minute)
	h := r.do(Request{Proc: 8, Handle: r.b.Root(), Name: "f"}).Handle
	want := bytes.Repeat([]byte("written "), 5000)
	r.do(Request{Proc: 7, Handle: h, Data: want})
	r.b.saveIdle()
	if n := r.b.Unsaved(); n != int64(len(want)) {
		t.Fatal("a busy file was saved early, left ", n)
	}
	r.b.unstable[r.b.set.List("/")[0].Inode].mtime -= int64(idle)
	r.b.saveIdle()
	if n := r.b.Unsaved(); n != 0 {
		t.Fatal("not saved: ", n)
	}
	r.sync()
	r.set.Close()
	r.open() // nothing is on this Mac now
	if got := r.do(Request{Proc: 6, Handle: h, Count: 1 << 20}).Data; !bytes.Equal(got, want) {
		t.Fatal("the server has ", len(got))
	}
}

// While one upload takes long and the journal is full, a large file is still
// taken at full speed until the buffer is full. A wait in here would hold up
// every other program that uses the drive.
func TestWorksetWritesDuringUpload(t *testing.T) {
	r := newWorksetRig(t, 1<<30, time.Minute)
	cold := r.do(Request{Proc: 8, Handle: r.b.Root(), Name: "cold"}).Handle
	r.do(Request{Proc: 7, Handle: cold, Data: make([]byte, 5000), Stability: 2})
	r.sync()
	r.set.Close()
	r.open() // nothing is on this Mac now
	t.Cleanup(func() { r.slow.Store(false) })
	r.slow.Store(true)
	const each = 1500 // parts in one file
	var h [3][]byte
	for i := range h {
		h[i] = r.do(Request{Proc: 8, Handle: r.b.Root(), Name: string(rune('a' + i))}).Handle
	}
	part := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	change := bytes.Repeat([]byte("changed "), bridge.MaxLocalSave/8) // more than there is room for
	var slowest, total time.Duration
	taken := 0
	for r.b.Unsaved() < maxBuffered/2 {
		start := time.Now()
		out, code := r.b.Do(r.ctx, Request{Proc: 7, Handle: h[taken/each], Offset: uint64(taken % each * len(part)), Count: uint32(len(part)), Data: part})
		if code != 0 || out.Synced || taken >= len(h)*each-1 {
			t.Fatal(code, out.Synced, taken)
		}
		took := time.Since(start)
		slowest, total = max(slowest, took), total+took
		taken++
	}
	t.Logf("%d MiB taken in %v, slowest %v", taken>>4, total, slowest)
	if taken < 1000 || slowest > 400*time.Millisecond {
		t.Fatal("writes waited for the upload")
	}
	r.do(Request{Proc: 7, Handle: cold, Offset: 100, Data: change})
	for _, u := range r.b.unstable {
		u.mtime = 0
	}
	r.b.saveIdle() // may look once for what surrounds the change
	start := time.Now()
	r.b.saveIdle()
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Fatal("a background save held up the mount for ", took)
	}
	r.slow.Store(false)
	r.do(Request{Proc: 21, Handle: cold})
	for i := range h {
		r.do(Request{Proc: 21, Handle: h[i]})
	}
	r.sync()
	if got := r.do(Request{Proc: 6, Handle: cold, Offset: 98, Count: 10}).Data; string(got) != "\x00\x00changed " {
		t.Fatalf("%q", got)
	}
	for _, i := range []int{0, taken / 2, taken - 1} {
		if got := r.do(Request{Proc: 6, Handle: h[i/each], Offset: uint64(i % each * len(part)), Count: uint32(len(part))}).Data; !bytes.Equal(got, part) {
			t.Fatal("content at ", i)
		}
	}
}
