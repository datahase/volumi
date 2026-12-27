package nfs3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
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

type fullDrive struct {
	store *drive.Store
	path  string
	b     *DriveBackend
	c     *bridge.Client
	root  []byte
	// legacy hides what servers from before the question do not say.
	legacy atomic.Bool
	counts atomic.Int32
}

func newFullDrive(t *testing.T, create func(string, int64) (*drive.Store, error), quota int64, held bool) *fullDrive {
	t.Helper()
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	d := &fullDrive{path: filepath.Join(dir, "store")}
	if d.store, err = create(filepath.Join(dir, "store"), quota); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.store.Close() })
	next := heldStore(d.store, new(atomic.Bool))
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("room") == "1" {
			d.counts.Add(1)
			if d.legacy.Load() {
				r.URL.RawQuery = ""
			}
		}
		next.ServeHTTP(w, r)
	}))
	t.Cleanup(api.Close)
	if d.c, err = bridge.New(api.URL, "synthetic", strings.Repeat("ab", 32)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.c.Close() })
	if err := d.c.Open(ctx, filepath.Join(dir, "journal"), false); err != nil {
		t.Fatal(err)
	}
	if held {
		if _, err := d.c.AcquireHold(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if d.b, d.root, err = NewDriveBackend(ctx, d.c); err != nil {
		t.Fatal(err)
	}
	return d
}

func (d *fullDrive) create(name string) ([]byte, uint32) {
	f, code := d.b.Do(context.Background(), Request{Proc: 8, Handle: d.root, Name: name})
	return f.Handle, code
}
func (d *fullDrive) write(h []byte, off int, data []byte) uint32 {
	_, code := d.b.Do(context.Background(), Request{Proc: 7, Handle: h, Stability: 2, Offset: uint64(off), Count: uint32(len(data)), Data: data})
	return code
}
func unlike(n, seed int) []byte { // no two blocks are equal
	data := make([]byte, n)
	for i := 0; i+8 <= n; i += 4096 {
		binary.BigEndian.PutUint64(data[i:], uint64(seed)<<32|uint64(i)|1)
	}
	return data
}

// A drive that fills up says so when a file is created. By the time a WRITE is
// refused macOS has told the program that all is well, and may lock up.
func TestRoomCheckRefusesNewFilesFirst(t *testing.T) {
	formats := map[string]func(string, int64) (*drive.Store, error){"indexed": drive.CreateIndexed, "journal": drive.CreateJournal}
	for name, create := range formats {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprint(name, "/held=", held), func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				const quota = 32 << 20
				d := newFullDrive(t, create, quota, held)
				d.b.EnableRoomCheck()
				var files [][]byte
				for i := 0; ; i++ {
					h, code := d.create(fmt.Sprint("f", i))
					if code == 28 {
						break
					}
					if code != 0 || i > 500 {
						t.Fatal(i, code)
					}
					if code := d.write(h, 0, unlike(200000, i)); code != 0 {
						t.Fatal("a write was refused after its file was accepted", i, code)
					}
					files = append(files, h)
				}
				if len(files) < 60 {
					t.Fatal("refused too early", len(files))
				}
				out, code := d.b.Do(ctx, Request{Proc: 18, Handle: d.root})
				if free := out.Capacity.Quota - out.Capacity.Used; code != 0 || free != 0 {
					t.Fatal("promises room for new files", code, free)
				}
				// Those that are open already can be finished, and nothing is lost.
				if code := d.write(files[0], 200000, unlike(200000, 9999)); code != 0 {
					t.Fatal("append", code)
				}
				for i, h := range files {
					r, code := d.b.Do(ctx, Request{Proc: 6, Handle: h, Count: 200000})
					if code != 0 || !bytes.Equal(r.Data, unlike(200000, i)) {
						t.Fatal("read", i, code)
					}
				}
				if held { // a group must not get past the check
					group := []exclusiveCall{{pendingWrite{handle: d.root, data: []byte("verify-1")}, "g1"}, {pendingWrite{handle: d.root, data: []byte("verify-2")}, "g2"}}
					if _, _, attempted := d.b.createGroup(ctx, group); attempted {
						t.Fatal("grouped files were not checked")
					}
				}
				asked := d.counts.Load()
				for range 50 {
					if _, code := d.create("again"); code != 28 {
						t.Fatal(code)
					}
				}
				if n := d.counts.Load() - asked; n > 10 {
					t.Fatal("asks the server on every refusal", n)
				}
				for i := range 20 {
					if _, code := d.b.Do(ctx, Request{Proc: 12, Handle: d.root, Name: fmt.Sprint("f", i)}); code != 0 {
						t.Fatal("remove", i, code)
					}
				}
				h, code := d.create("after")
				if name == "journal" { // this format returns no space
					if code != 28 {
						t.Fatal("after deleting", code)
					}
					return
				}
				if code != 0 || d.write(h, 0, unlike(200000, 7777)) != 0 {
					t.Fatal("after deleting", code)
				}
			})
		}
	}
}

// Refused files must not postpone the count that would accept them again.
func TestRoomCheckNoticesRoomMadeElsewhere(t *testing.T) {
	d := newFullDrive(t, drive.CreateIndexed, 32<<20, false)
	d.b.EnableRoomCheck()
	if _, code := d.create("a"); code != 0 {
		t.Fatal(code)
	}
	d.b.room.full, d.b.room.left, d.b.room.at = true, 0, time.Now()
	for end := time.Now().Add(4 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if _, code := d.create("b"); code == 0 {
			return
		} else if code != 28 || time.Now().After(end) {
			t.Fatal(code)
		}
	}
}

func TestRoomCheckOnOlderServer(t *testing.T) {
	d := newFullDrive(t, drive.CreateIndexed, 8<<20, false)
	d.legacy.Store(true)
	d.b.EnableRoomCheck()
	for i := 0; ; i++ {
		h, code := d.create(fmt.Sprint("f", i))
		if code == 0 {
			code = d.write(h, 0, unlike(200000, i))
		}
		if code == 28 && i > 20 { // as before: the server alone decides
			return
		}
		if code != 0 {
			t.Fatal(i, code)
		}
	}
}

// Room counts the lifetime limit of changes as well.
func TestRoomCheckChangeLimit(t *testing.T) {
	room := int64(1 << 30)
	left := 5000
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"revision": 1, "used": 1, "quota": int64(1 << 31), "room": room, "changesLeft": left})
	}))
	defer api.Close()
	c, err := bridge.New(api.URL, "synthetic", strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if n, ok, err := c.Room(context.Background()); err != nil || !ok || n != room-128<<20 {
		t.Fatal(n, ok, err)
	}
	left = 1000
	if n, ok, err := c.Room(context.Background()); err != nil || !ok || n != 0 {
		t.Fatal(n, ok, err)
	}
}

// The lock-up needs a reply that tells the smaller size while macOS still
// pushes refused pages out. Replay that traffic and look at every reply.
func TestRefusedWriteKeepsSizeUntold(t *testing.T) {
	now := time.Now()
	refusalClock = func() time.Time { return now }
	defer func() { refusalClock = time.Now }()
	pass := func(d time.Duration) { now = now.Add(d) }
	d := newFullDrive(t, drive.CreateIndexed, 4<<20, false)
	s := &Service{Stable: true, Backend: d.b, Verifier: [8]byte{1}}
	ctx := context.Background()
	h, code := d.create("file")
	if code != 0 {
		t.Fatal(code)
	}
	other, _ := d.create("other")
	call := func(proc uint32, args writer3) (uint32, []byte) {
		t.Helper()
		body := s.Call(ctx, proc, args)
		return binary.BigEndian.Uint32(body), body[4:]
	}
	object := func(h []byte) (w writer3) { w.opaque(h); return }
	push := func(off, n, seed int) uint32 {
		w := object(h)
		w.hyper(uint64(off))
		w.word(uint32(n))
		w.word(0)
		w.opaque(unlike(n, seed))
		status, body := call(7, w)
		if status != 0 && !bytes.Equal(body, make([]byte, 8)) {
			t.Fatal("a refusal tells attributes")
		}
		return status
	}
	saved := 0
	for push(saved, 256<<10, saved) == 0 {
		saved += 256 << 10
	}
	if saved == 0 {
		t.Fatal("nothing fits", push(0, 256<<10, 0))
	}
	name := object(d.root)
	name.opaque([]byte("file"))
	access := object(h)
	access.word(63)
	read := object(h)
	read.hyper(0)
	read.word(4096)
	mode := object(h)
	for _, v := range []uint32{1, 0600, 0, 0, 0, 0, 0, 0} {
		mode.word(v)
	}
	commit := object(h)
	commit.hyper(0)
	commit.word(0)
	silent := func() {
		t.Helper()
		if status, _ := call(1, object(h)); status != jukebox {
			t.Fatal("GETATTR", status)
		}
		if status, body := call(3, name); status != 0 || binary.BigEndian.Uint32(body[4+32:]) != 0 {
			t.Fatal("LOOKUP", status)
		}
		if status, body := call(4, access); status != 0 || len(body) != 8 || binary.BigEndian.Uint32(body[4:])&1 == 0 {
			t.Fatal("ACCESS", status, body)
		}
		if status, body := call(6, read); status != 0 || binary.BigEndian.Uint32(body) != 0 || !bytes.Equal(body[16:], unlike(4096, 0)) {
			t.Fatal("READ", status)
		}
		if status, body := call(2, mode); status != 0 || !bytes.Equal(body, make([]byte, 8)) {
			t.Fatal("SETATTR", status)
		}
		if status, body := call(21, commit); status != 0 || !bytes.Equal(body[:8], make([]byte, 8)) {
			t.Fatal("COMMIT", status)
		}
		// Nobody else waits, and the folder still lists.
		if status, _ := call(1, object(other)); status != 0 {
			t.Fatal("other file", status)
		}
		if status, _ := call(1, object(d.root)); status != 0 {
			t.Fatal("root", status)
		}
	}
	// macOS pushes the same bytes again in pieces, for longer than the pause.
	for i := range 8 {
		silent()
		pass(refusalQuiet / 4)
		if status := push(saved+(i%4)<<16, 64<<10, 1000+i); status != 28 && status != 0 {
			t.Fatal(status)
		} else if status == 0 {
			// It fits after all. That is still the same pushing.
			silent()
		}
	}
	pass(refusalQuiet)
	status, body := call(1, object(h))
	if status != 0 || binary.BigEndian.Uint64(body[20:]) < uint64(saved) {
		t.Fatal("size afterwards", status)
	}
	for off := 0; off < saved; off += 256 << 10 {
		r, code := d.b.Do(ctx, Request{Proc: 6, Handle: h, Offset: uint64(off), Count: 256 << 10})
		if code != 0 || !bytes.Equal(r.Data, unlike(256<<10, off)) {
			t.Fatal("an acknowledged write changed", off, code)
		}
	}
	s.refused.note(h, true)
	pass(refusalQuiet * 3 / 4)
	s.refused.note(h, false) // one of the pieces fits
	pass(refusalQuiet * 3 / 4)
	if status, _ := call(1, object(h)); status != jukebox {
		t.Fatal("told between the pieces", status)
	}
	pass(refusalQuiet)
	s.refused.note(other, false)
	if len(s.refused.last) != 0 {
		t.Fatal("refusals are never forgotten", len(s.refused.last))
	}
}

// What a program was told is saved does not depend on the pause above. With no
// pause at all, each acknowledged piece is in the server's store after a restart,
// and no refused one is, whether the drive fills by appending or overwriting.
func TestRefusalNeedsNoClockToKeepData(t *testing.T) {
	now := time.Now()
	refusalClock = func() time.Time { now = now.Add(time.Hour); return now }
	defer func() { refusalClock = time.Now }()
	for name, create := range map[string]func(string, int64) (*drive.Store, error){"indexed": drive.CreateIndexed, "journal": drive.CreateJournal} {
		for _, grows := range []bool{true, false} {
			t.Run(fmt.Sprint(name, "/append=", grows), func(t *testing.T) {
				d := newFullDrive(t, create, 6<<20, false)
				h, code := d.create("file")
				if code != 0 {
					t.Fatal(code)
				}
				const piece = 64 << 10
				var want []byte
				refused := 0
				for i := 0; i < 400 && refused < 12; i++ {
					off := i % 8 * piece
					if grows {
						off = len(want)
					}
					data := unlike(piece, i+1)
					switch code := d.write(h, off, data); code {
					case 0:
						if off == len(want) {
							want = append(want, data...)
						}
						copy(want[off:], data)
					case 28:
						refused++
					default:
						t.Fatal(i, code)
					}
					if _, code := d.b.Do(context.Background(), Request{Proc: 21, Handle: h}); code != 0 {
						t.Fatal("commit", code)
					}
				}
				if refused == 0 && (grows || name == "journal") {
					t.Fatal("never full")
				}
				quota := d.store.Status().Quota
				if err := d.store.Close(); err != nil {
					t.Fatal(err)
				}
				s, err := drive.OpenExisting(d.path, quota)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				w := httptest.NewRecorder()
				s.ServeHTTP(w, httptest.NewRequest("GET", "/v1/stat?path=/file", nil))
				var got drive.Entry
				if json.Unmarshal(w.Body.Bytes(), &got); got.Size != int64(len(want)) || got.Hash != fmt.Sprintf("%x", sha256.Sum256(want)) {
					t.Fatal("stored content differs", w.Code, got.Size, len(want))
				}
			})
		}
	}
}

// The local-first drive counts on its own, and refuses in the same order.
// Every format keeps room for deletes. A server from before that does not say so
// for the older ones. Then this Mac refuses, rather than accept a delete that
// could hold back everything behind it.
func TestLocalFirstRefusesNewFilesFirst(t *testing.T) {
	t.Run("indexed", func(t *testing.T) { testLocalFirstFull(t, drive.CreateIndexed, false) })
	t.Run("journal", func(t *testing.T) { testLocalFirstFull(t, drive.CreateJournal, false) })
	t.Run("older server", func(t *testing.T) { testLocalFirstFull(t, drive.CreateJournal, true) })
}

func testLocalFirstFull(t *testing.T, create func(string, int64) (*drive.Store, error), older bool) {
	ctx := context.Background()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0700)
	store, err := create(filepath.Join(dir, "store"), 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	next := heldStore(store, new(atomic.Bool))
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !older || r.URL.Query().Get("room") != "1" {
			next.ServeHTTP(w, r)
			return
		}
		got := httptest.NewRecorder()
		next.ServeHTTP(got, r)
		var fields map[string]any
		json.Unmarshal(got.Body.Bytes(), &fields)
		delete(fields, "removalsLeft")
		json.NewEncoder(w).Encode(fields)
	}))
	defer api.Close()
	set, err := bridge.OpenWorkingSet(ctx, api.URL, "synthetic", strings.Repeat("ab", 32), filepath.Join(dir, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	defer set.Close()
	b, root, err := NewWorksetBackend(set)
	if err != nil {
		t.Fatal(err)
	}
	call := func(r Request) (Result, uint32) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); ; {
			out, code := b.Do(ctx, r)
			if code != jukebox {
				return out, code
			}
			if time.Now().After(end) {
				t.Fatal("postponed forever", r.Proc, set.Status())
			}
		}
	}
	small, code := call(Request{Proc: 8, Handle: root, Name: "s"}) // changing it costs no more than a delete
	if code != 0 {
		t.Fatal(code)
	}
	for i := 0; ; i++ {
		f, code := call(Request{Proc: 8, Handle: root, Name: fmt.Sprint("f", i)})
		if code == 28 && i > 60 {
			break
		}
		if code != 0 {
			t.Fatal("create", i, code)
		}
		data := unlike(200000, i)
		if _, code := call(Request{Proc: 7, Handle: f.Handle, Stability: 2, Count: uint32(len(data)), Data: data}); code != 0 {
			t.Fatal("a write was refused after its file was accepted", i, code)
		}
	}
	if c := set.Capacity(); c.Quota-c.Used > 200000 {
		t.Fatal("promises room for new files", c)
	}
	reclaims := strings.HasSuffix(t.Name(), "indexed")
	f, code := call(Request{Proc: 3, Handle: root, Name: "f0"})
	longer := uint64(400000) // refused like a new file, before it holds data
	if _, code := call(Request{Proc: 2, Handle: f.Handle, Size: &longer}); code != 28 {
		t.Fatal("made longer in advance", code)
	}
	// Use up what is left for finishing open files as well.
	for off, size := 200000, 1<<20; code == 0 && size > 4096; {
		data := unlike(size, 1e6+off)
		if _, code := call(Request{Proc: 7, Handle: f.Handle, Stability: 2, Offset: uint64(off), Count: uint32(size), Data: data}); code == 28 {
			size /= 2
		} else if code != 0 {
			t.Fatal("append", code)
		} else {
			off += size
		}
	}
	for i, code := uint32(0), uint32(0); code == 0; i++ {
		mode := 0600 + i%2
		_, code = call(Request{Proc: 2, Handle: small.Handle, Mode: &mode})
	}
	refused := 0
	for i := range 20 {
		if _, code := call(Request{Proc: 12, Handle: root, Name: fmt.Sprint("f", i)}); code == 28 {
			refused++
		} else if code != 0 {
			t.Fatal("remove", code)
		}
	}
	if older != (refused == 20) || !older && refused != 0 {
		t.Fatal("deletes refused", refused)
	}
	if _, code := call(Request{Proc: 8, Handle: root, Name: "after"}); reclaims != (code == 0) {
		t.Fatal("after deleting", code)
	}
	if err := set.WaitVerified(ctx, set.Staged()); err != nil {
		t.Fatal(err)
	}
}
