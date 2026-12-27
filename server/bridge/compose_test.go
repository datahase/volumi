package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path"
	"reflect"
	"testing"
	"time"

	"volumi.local/server/drive"
)

func frame(rev uint64, ops ...drive.Operation) drive.Mutation {
	m := drive.Mutation{ExpectedRevision: rev, Ops: ops}
	m.ID = sealFrame("h", m)
	return m
}
func kinds(m drive.Mutation) (out []string) {
	for _, op := range m.Ops {
		out = append(out, op.Kind+" "+op.Path)
	}
	return
}

func TestComposeOrder(t *testing.T) {
	patch := func(p, data string, off, size int) []drive.Operation {
		return fileEdit{path: p, offset: off, data: []byte(data), size: size, mode: 0600, mtime: 1}.ops()
	}
	create := func(p, data string) []drive.Operation {
		return fileEdit{path: p, create: true, data: []byte(data), mode: 0600, mtime: 1}.ops()
	}
	rename := drive.Operation{Kind: "rename", Path: "/t", To: "/a"}
	var frames []drive.Mutation
	for i, ops := range [][]drive.Operation{
		create("/t", "one"), patch("/t", "two", 3, 6), patch("/t", "!", 6, 7), // one create
		{rename},
		patch("/a", "X", 0, 7), patch("/a", "Y", 1, 7), // after the rename, never inside the create
	} {
		frames = append(frames, frame(uint64(i), ops...))
	}
	m, n, err := compose("h", 9, frames)
	if err != nil || n != 6 || m.ExpectedRevision != 9 || !reflect.DeepEqual(kinds(m), []string{"create /t", "rename /t", "write /a", "setattr /a"}) ||
		string(m.Ops[0].Data) != "onetwo!" || string(m.Ops[2].Data) != "XY" {
		t.Fatal(kinds(m), n, err)
	}
	if again, _, _ := compose("h", 9, frames); !reflect.DeepEqual(again, m) {
		t.Fatal("not reproducible")
	}
	other := frames[2]
	other.Ops = patch("/t", "?", 6, 7)
	if _, _, err := compose("h", 9, []drive.Mutation{frames[0], frames[1], other}); !errors.Is(err, ErrJournal) {
		t.Fatal("altered frame accepted", err)
	}
	if _, _, err := compose("h", 9, []drive.Mutation{frames[0], frames[2]}); !errors.Is(err, ErrJournal) {
		t.Fatal("gap accepted", err)
	}
}

func TestComposeBounds(t *testing.T) {
	var frames []drive.Mutation
	for i := 0; i < 70; i++ {
		frames = append(frames, frame(uint64(i), fileEdit{path: fmt.Sprintf("/f%d", i), create: true, mode: 0600}.ops()...))
	}
	if m, n, err := compose("h", 0, frames); err != nil || n != 64 || len(m.Ops) != 64 {
		t.Fatal(n, err)
	}
	// Appends to one file merge until the payload bound, and a cut in the
	// middle of a merge must not leak bytes of the excluded frame.
	const part = 1 << 20
	frames = nil
	for i := 0; i < 6; i++ {
		data := bytes.Repeat([]byte{byte(i + 1)}, part)
		frames = append(frames, frame(uint64(i), fileEdit{path: "/big", offset: i * part, data: data, size: (i + 1) * part, mode: 0600}.ops()...))
	}
	m, n, err := compose("h", 0, frames)
	if err != nil || n != 4 || len(m.Ops) != 2 || len(m.Ops[0].Data) != 4*part || m.Ops[0].Data[4*part-1] != 4 {
		t.Fatal(kinds(m), n, err)
	}
	// Scattered patches of a large file exceed the server's rehash budget.
	frames = nil
	for i := 0; i < 20; i++ {
		frames = append(frames, frame(uint64(i), fileEdit{path: "/big", offset: i * 100, data: []byte{1}, size: maxLocalFile, mode: 0600}.ops()...))
	}
	if _, n, err = compose("h", 0, frames); err != nil || n != maxBatchWork/maxLocalFile {
		t.Fatal(n, err)
	}
}

func (n *localNode) bytes() []byte { return n.content(0, n.size) }

// evictAll drops whatever the server holds, as memory pressure would.
func (w *WorkingSet) evictAll(n *localNode) {
	for i := range n.chunks {
		if c := &n.chunks[i]; c.data != nil && c.gen <= w.verified {
			c.sum = hashOf(c.data)
			w.hot -= len(c.data)
			c.data = nil
		}
	}
}

// model is an independent reference: plain maps, applied one change at a time.
type modelFile struct {
	data []byte
	mode uint32
}

// Random histories with hard links, renames, removals and partial writes, a
// server that loses replies and restarts, and a writer that crashes. The
// server must end with exactly the model's tree, whatever the batches were.
//
// Chunks of four bytes put every edit across chunk bounds, and random eviction
// leaves files partly cold. No write may ever wait for the bytes around it.
func TestWorksetRandomHistories(t *testing.T) {
	size, fill := chunkSize, zeroFill
	chunkSize, zeroFill = 4, 5
	t.Cleanup(func() { chunkSize, zeroFill = size, fill })
	for seed := int64(1); seed <= 12; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			rng := rand.New(rand.NewSource(seed))
			srv, dir := newRestartable(t), privatePath(t)
			w := openSet(t, ctx, srv.url(), dir)
			files := map[string]*modelFile{}
			for _, d := range []string{"/d", "/e"} {
				if _, err := w.StageChange(drive.Operation{Kind: "mkdir", Path: d, Mode: 0755}); err != nil {
					t.Fatal(err)
				}
			}
			spot := func() string {
				return path.Join([]string{"/", "/d", "/e"}[rng.Intn(3)], fmt.Sprintf("n%d", rng.Intn(6)))
			}
			for step := 0; step < 260; step++ {
				p, to := spot(), spot()
				f, dest := files[p], files[to]
				var err error
				switch k := rng.Intn(12); {
				case f == nil && k < 8:
					data := make([]byte, rng.Intn(5))
					rng.Read(data)
					if _, err = w.StageSave(LocalEdit{Path: p, Create: true, Data: data}); err == nil {
						files[p] = &modelFile{data, 0600}
					}
				case f == nil:
					if _, err = w.StageChange(drive.Operation{Kind: "unlink", Path: p}); err == nil {
						t.Fatal("removed nothing")
					}
					err = nil
				case k < 5:
					data := make([]byte, 1+rng.Intn(9))
					rng.Read(data)
					off := rng.Intn(len(f.data) + 9)
					e := LocalEdit{Path: p, Offset: off, Data: data}
					next := bytes.Clone(f.data)
					if rng.Intn(3) == 0 {
						n := rng.Intn(20)
						e.Truncate = &n
						next = append(next[:len(next):len(next)], make([]byte, 20)...)[:n:n]
					}
					next = splice(next, data, off)
					if _, err = w.StageSave(e); err == nil {
						f.data = next
					}
				case k < 6:
					mode := []uint32{0600, 0444, 0755}[rng.Intn(3)]
					if _, err = w.StageSave(LocalEdit{Path: p, Mode: &mode}); err == nil {
						f.mode = mode
					}
				case k < 8:
					if _, err = w.StageChange(drive.Operation{Kind: "unlink", Path: p}); err == nil {
						delete(files, p)
					}
				case k < 10 && p != to:
					if _, err = w.StageChange(drive.Operation{Kind: "rename", Path: p, To: to}); err == nil && f != dest {
						files[to] = f
						delete(files, p)
					}
				case dest == nil:
					if _, err = w.StageChange(drive.Operation{Kind: "link", Path: p, To: to}); err == nil {
						files[to] = f
					}
				}
				if err != nil {
					t.Fatal(step, p, to, err)
				}
				w.mu.Lock()
				for _, n := range w.nodes {
					if rng.Intn(20) == 0 {
						w.evictAll(n)
					}
				}
				w.mu.Unlock()
				if f := files[p]; f != nil {
					if err := w.Fetch(ctx, p); err != nil && !errors.Is(err, ErrCold) && !errors.Is(err, ErrUnreachable) {
						t.Fatal(step, err)
					} else if got, _, _, e := w.Local(p); err == nil && (e != nil || !bytes.Equal(got, f.data)) {
						t.Fatalf("%d %s: %x %v, want %x", step, p, got, e, f.data)
					}
				}
				switch rng.Intn(40) {
				case 0:
					srv.drop.Store(1)
				case 1:
					srv.stop()
					srv.start()
				case 2:
					w.Reconnect(ctx)
				case 3: // whole directory, with everything in it
					for _, op := range [][2]string{{"/e", "/tmpdir"}, {"/tmpdir", "/e"}} {
						if _, err := w.StageChange(drive.Operation{Kind: "rename", Path: op[0], To: op[1]}); err != nil {
							t.Fatal(err)
						}
					}
				case 4: // the writer dies with whatever it has journaled
					ids := map[string]uint64{}
					for p := range files {
						e, _ := w.Stat(p)
						ids[p] = e.Inode
					}
					if err := w.Close(); err != nil {
						t.Fatal(err)
					}
					w = openSet(t, ctx, srv.url(), dir)
					for p, id := range ids {
						// An open handle must still name the same file.
						if e, err := w.Stat(p); err != nil || e.Inode != id {
							t.Fatal("identity changed by a restart", p, id, e.Inode, err)
						}
					}
				}
			}
			srv.drop.Store(0)
			last := w.Staged()
			for {
				err := w.WaitVerified(ctx, last)
				if err == nil {
					break
				}
				if !errors.Is(err, ErrUnreachable) {
					t.Fatal(err)
				}
				if err := w.Reconnect(ctx); err != nil {
					t.Fatal(err)
				}
			}
			want := map[string]string{"/d": "dir 755 \"\" ", "/e": "dir 755 \"\" "}
			for p, f := range files {
				want[p] = fmt.Sprintf("file %o \"\" %x", f.mode, f.data)
			}
			sameTree(t, remoteTree(t, ctx, srv.url()), want)
			sameTree(t, localTree(t, ctx, w), want)
			rev := srv.peer.store.Status().Revision
			if rev*2 > last {
				t.Fatal("no batching", rev, last)
			}
			// Hard links share one identity here and on the server.
			for a, f := range files {
				for b, g := range files {
					ea, _ := w.Stat(a)
					eb, _ := w.Stat(b)
					if (f == g) != (ea.Inode == eb.Inode) {
						t.Fatal("identity", a, b)
					}
				}
			}
			t.Logf("%d local changes in %d server revisions", last, rev)
		})
	}
}

// Larger than one transaction, over several frames, then patched while cold.
func TestWorksetLargeFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	srv, dir := newRestartable(t), privatePath(t)
	w := openSet(t, ctx, srv.url(), dir)
	data := make([]byte, 9<<20+17)
	rand.New(rand.NewSource(1)).Read(data)
	r, err := w.Save(LocalEdit{Path: "/big", Create: true})
	must(t, r, err)
	for at := 0; at < len(data); at += MaxLocalSave {
		r, err = w.Save(LocalEdit{Path: "/big", Offset: at, Data: data[at:min(len(data), at+MaxLocalSave)]})
		must(t, r, err)
	}
	if err := w.WaitVerified(ctx, r.Generation); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w = openSet(t, ctx, srv.url(), dir)
	if _, _, _, err := w.Local("/big"); !errors.Is(err, ErrCold) {
		t.Fatal(err)
	}
	if err := w.Fetch(ctx, "/big"); err != nil {
		t.Fatal(err)
	}
	srv.http.Close()
	r, err = w.Save(LocalEdit{Path: "/big", Offset: 5 << 20, Data: []byte("patched")})
	last := must(t, r, err)
	copy(data[5<<20:], "patched")
	waitState(t, w, "offline")
	if s := w.Status(); s.JournalBytes > 4096 {
		t.Fatal("a small patch journaled the whole file", s.JournalBytes)
	}
	w.Close()
	srv.stop()
	srv.start()
	w = openSet(t, ctx, srv.url(), dir)
	if err := w.WaitVerified(ctx, last); err != nil {
		t.Fatal(err)
	}
	if err := w.Fetch(ctx, "/big"); err != nil {
		t.Fatal(err)
	}
	if got, _, _, err := w.Local("/big"); err != nil || !bytes.Equal(got, data) {
		t.Fatal("content", err)
	}
	size := MaxLocalFile + 1
	if _, err := w.Save(LocalEdit{Path: "/big", Truncate: &size}); err == nil {
		t.Fatal("over the bound")
	}
}

// The mark is durable but the request never left. The same transaction, not a
// larger one, must be sent after the restart.
func TestWorksetMarkedNotSent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srv, dir := newRestartable(t), privatePath(t)
	w := openSet(t, ctx, srv.url(), dir)
	srv.http.Close()
	r, err := w.Save(LocalEdit{Path: "/a", Create: true, Data: []byte("1")})
	must(t, r, err)
	waitState(t, w, "offline")
	_, mark := w.q.Remote()
	r, err = w.Save(LocalEdit{Path: "/a", Data: []byte("2")})
	last := must(t, r, err)
	w.Close()
	srv.stop()
	srv.start()
	w = openSet(t, ctx, srv.url(), dir)
	if err := w.WaitVerified(ctx, last); err != nil {
		t.Fatal(err)
	}
	var receipt drive.Receipt
	if mark == nil || mark.Count != 1 || w.c.request(ctx, "GET", "mutations/"+mark.ID, nil, &receipt) != nil || receipt.Digest != mark.Digest || receipt.Revision != 1 {
		t.Fatal("different transaction", mark, receipt)
	}
}

// Concurrent changes share syncs, and none is reported before its own.
func TestWorksetGroupCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srv, dir := newRestartable(t), privatePath(t)
	w := openSet(t, ctx, srv.url(), dir)
	start := time.Now()
	const n = 400
	var last uint64
	for i := 0; i < n; i++ {
		r, err := w.StageSave(LocalEdit{Path: fmt.Sprintf("/f%d", i), Create: true, Data: []byte{byte(i)}})
		last = must(t, r, err)
	}
	if s := w.Status(); s.Local > last {
		t.Fatal(s)
	}
	if err := w.Settle(last); err != nil || w.Status().Local < last {
		t.Fatal(err, w.Status())
	}
	local := time.Since(start)
	if err := w.WaitVerified(ctx, last); err != nil {
		t.Fatal(err)
	}
	if err := w.Settle(last + 1); err == nil {
		t.Fatal("settled the future")
	}
	t.Logf("%d creates durable here in %v, on the server in %v, %d revisions", n, local, time.Since(start), srv.peer.store.Status().Revision)
}
