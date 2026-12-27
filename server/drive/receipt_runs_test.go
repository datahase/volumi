package drive

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"time"
)

const indexQuota = 512 << 20

func openIndexed(t *testing.T, s *Store) *Store {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenExisting(s.root, indexQuota)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func change(i uint64) []byte {
	op := Operation{Kind: "replace", Path: "/file", Data: fmt.Appendf(nil, "v%d", i%7)}
	switch {
	case i == 0:
		op.Kind = "create"
	case i%16 == 1:
		op = Operation{Kind: "create", Path: "/other"}
	case i%16 == 9:
		op = Operation{Kind: "unlink", Path: "/other"}
	}
	return mutation(fmt.Sprintf("change-%d", i), i, op)
}

func wantReceipt(i uint64) Receipt {
	return Receipt{i + 1, digest(change(i)), fmt.Sprintf("change-%d", i)}
}

// aged makes a synthetic full-catalog store that already has n receipts.
func aged(t *testing.T, n uint64) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "old"), indexQuota)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	check[Receipt](t, s, mutations, change(0))
	check[Receipt](t, s, mutations, change(1))
	c := s.state
	c.Revision = n
	c.Receipts = make(map[string]Receipt, n)
	for i := range n {
		r := wantReceipt(i)
		c.Receipts[r.ID] = r
	}
	if err := s.publish(c, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	return openIndexed(t, s)
}

func agedIndex(t *testing.T, n uint64) *Store {
	t.Helper()
	s, err := CopyToIndexed(aged(t, n), filepath.Join(t.TempDir(), "new"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// Every change is a real commit through the request handler. Run the full
// length without -short, on a memory-backed TMPDIR.
func TestIndexedLifetime(t *testing.T) {
	total := uint64(runMax + 1200)
	if testing.Short() {
		total = 5000
	}
	s, err := CreateIndexed(filepath.Join(t.TempDir(), "store"), indexQuota)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	replay := func(i uint64) {
		t.Helper()
		before := s.Status()
		if got := check[Receipt](t, s, mutations, change(i)); got != wantReceipt(i) || s.Status() != before {
			t.Fatal("replay", i, got)
		}
		if got := check[Receipt](t, s, fmt.Sprintf("%s/change-%d", mutations, i), nil); got != wantReceipt(i) {
			t.Fatal("lookup", i, got)
		}
	}
	var spent [2]time.Duration
	largest := 0
	for i := range total {
		start := time.Now()
		if got := check[Receipt](t, s, mutations, change(i)); got != wantReceipt(i) {
			t.Fatal(i, got)
		}
		if i < 1000 {
			spent[0] += time.Since(start)
		} else if i >= total-1000 {
			spent[1] += time.Since(start)
		}
		largest = max(largest, int(s.catalogSize))
		if len(s.state.Receipts) >= runBase || len(s.state.Pages) > 2*(runFanout-1)+int(i/runMax)+1 {
			t.Fatal("unbounded", i, len(s.state.Receipts), len(s.state.Pages))
		}
		if i%runBase >= runBase-2 && i%(8*runBase) >= 7*runBase || i%runBase == 0 {
			replay(i) // on both sides of a compaction
			replay(i / 2)
			replay(0)
			expectFailure(t, s, mutations+"/never", nil, missing)
		}
		if i%(total/4) == total/4-1 {
			s = openIndexed(t, s)
		}
	}
	if status := check[volumeStatus](t, s, "/v1/status", nil); status.Revision != total || !status.Unlimited {
		t.Fatal(status)
	}
	for i := range total {
		if got, ok, err := s.receipt(wantReceipt(i).ID); err != nil || !ok || got != wantReceipt(i) {
			t.Fatal(i, got, ok, err)
		}
	}
	expectFailure(t, s, mutations, mutation("change-3", total, Operation{Kind: "unlink", Path: "/file"}), reused)
	expectFailure(t, s, mutations, mutation("late", 3, Operation{Kind: "unlink", Path: "/file"}), stale)
	check[Receipt](t, s, mutations, mutation("remove", total, Operation{Kind: "unlink", Path: "/file"}))
	check[stableEvidence](t, s, stableURL+fmt.Sprint(total+1), nil)
	start := time.Now()
	s = openIndexed(t, s)
	expectFailure(t, s, "/v1/stat?path=/file", nil, missing)
	t.Logf("changes=%d first1000=%s last1000=%s reopen=%s largest-catalog=%d runs=%d used=%d", total+1, spent[0], spent[1], time.Since(start), largest, len(s.state.Pages), s.used)
}

// The old formats refuse everything at the cap, deletes included. A copy
// continues, still answers a lost reply, and leaves its source untouched.
func TestIndexedCopyAtOldLimit(t *testing.T) {
	old := aged(t, maxReceipts)
	remove := mutation("remove", maxReceipts, Operation{Kind: "unlink", Path: "/other"})
	expectFailure(t, old, mutations, remove, full)
	before, _ := migrationFiles(t, old.root)
	s, err := CopyToIndexed(old, filepath.Join(t.TempDir(), "new"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, i := range []uint64{0, 1, 40000, maxReceipts - 1} {
		if got := check[Receipt](t, s, mutations, change(i)); got != wantReceipt(i) {
			t.Fatal(i, got)
		}
	}
	last := check[Receipt](t, s, mutations, remove)
	for i := range uint64(300) {
		check[Receipt](t, s, mutations, mutation(fmt.Sprint("next", i), last.Revision+i, Operation{Kind: "chmod", Path: "/file", Mode: 0600 + uint32(i%2)}))
	}
	s = openIndexed(t, s)
	if check[Receipt](t, s, mutations, remove) != last {
		t.Fatal("lost reply")
	}
	if after, _ := migrationFiles(t, old.root); !maps.Equal(before, after) {
		t.Fatal("source changed")
	}
	old = openIndexed(t, old) // rollback before the copy is used
	if old.Status().Revision != maxReceipts || old.state.Format != 2 {
		t.Fatal(old.Status())
	}
	exact(t, old, "/other", nil)
}

func TestIndexedCopyFormats(t *testing.T) {
	for format := 1; format <= logFormat; format++ {
		t.Run(fmt.Sprint(format), func(t *testing.T) {
			create := Open
			if format == 4 || format == 5 {
				create = CreatePaged
			} else if format == logFormat {
				create = CreateJournal
			}
			old, err := create(filepath.Join(t.TempDir(), "old"), indexQuota)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { old.Close() })
			if format == 1 {
				old.state.Format = 1
			}
			if format == 3 || format >= 5 {
				for i := 0; i < baseStride; i += 64 {
					var ops []Operation
					for j := i; j < i+64; j++ {
						ops = append(ops, Operation{Kind: "create", Path: fmt.Sprintf("/f%d", j), Data: []byte("base")})
					}
					check[Receipt](t, old, mutations, mutation(fmt.Sprint(i), old.Status().Revision, ops...))
				}
			}
			data := bytes.Repeat([]byte("x"), blockSize+7)
			body := mutation("first", old.Status().Revision, Operation{Kind: "create", Path: "/a", Data: data}, Operation{Kind: "link", Path: "/a", To: "/b"}, Operation{Kind: "symlink", Path: "/s", Target: "a"})
			r := check[Receipt](t, old, mutations, body)
			old = openIndexed(t, old)
			before, _ := migrationFiles(t, old.root)
			s, err := CopyToIndexed(old, filepath.Join(t.TempDir(), "new"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			for range 2 {
				if s.Status().Revision != old.Status().Revision || s.state.Next != old.state.Next || !maps.Equal(s.state.Live.Paths, old.state.Live.Paths) || !reflect.DeepEqual(s.state.Live.Nodes, old.state.Live.Nodes) {
					t.Fatal("metadata changed")
				}
				exact(t, s, "/b", data)
				if check[Receipt](t, s, mutations, body) != r {
					t.Fatal("replay")
				}
				if _, used := migrationFiles(t, s.root); used != s.used {
					t.Fatal("accounting", used, s.used)
				}
				s = openIndexed(t, s)
			}
			if after, _ := migrationFiles(t, old.root); !maps.Equal(before, after) {
				t.Fatal("source changed")
			}
			if _, err := CopyToIndexed(s, filepath.Join(t.TempDir(), "again")); err == nil {
				t.Fatal("copied an indexed store")
			}
		})
	}
}

// Stop at every publication stage of every compaction size. The change is
// either fully committed or absent, and its exact retry always settles it.
func TestIndexedCompactionCrash(t *testing.T) {
	for _, n := range []uint64{runBase, runBase * runFanout, runMax} {
		seed := agedIndex(t, n-1)
		if err := seed.Close(); err != nil {
			t.Fatal(err)
		}
		for _, step := range []string{"blob-sync", "blob-rename", "blob-directory", "catalog-sync", "catalog-rename", "catalog-directory"} {
			t.Run(fmt.Sprintf("%d/%s", n, step), func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "store")
				if err := os.CopyFS(dir, os.DirFS(seed.root)); err != nil {
					t.Fatal(err)
				}
				if err := exec.Command("chmod", "-R", "go=", dir).Run(); err != nil {
					t.Fatal(err)
				}
				s, err := OpenExisting(dir, indexQuota)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s.Close() })
				end := mutation("end", n-1, Operation{Kind: "rename", Path: "/file", To: "/done"})
				hit := false
				s.fault = func(point string) error {
					if point == step {
						hit = true
						return syscall.EIO
					}
					return nil
				}
				if w := request(s, mutations, end); w.Code < 400 || !hit {
					t.Fatal(w.Code, hit)
				}
				if s.state.Revision != n-1 || len(s.state.Receipts) != runBase-1 {
					t.Fatal("published")
				}
				s = openIndexed(t, s)
				if committed := step == "catalog-directory"; (s.state.Revision == n) != committed {
					t.Fatal(s.state.Revision)
				}
				rival := mutation("rival", n-1, Operation{Kind: "unlink", Path: "/file"})
				want := Receipt{n, digest(end), "end"}
				if got := check[Receipt](t, s, mutations, end); got != want {
					t.Fatal(got)
				}
				if len(s.state.Pages) != 1 || runRecords(s.state.Pages[0]) != n || len(s.state.Receipts) != 0 {
					t.Fatal("not compacted", len(s.state.Pages))
				}
				expectFailure(t, s, mutations, rival, stale)
				s = openIndexed(t, s)
				for _, i := range []uint64{0, n / 2, n - 2} {
					if got := check[Receipt](t, s, mutations, change(i)); got != wantReceipt(i) {
						t.Fatal(i, got)
					}
				}
				if got := check[Receipt](t, s, mutations+"/end", nil); got != want {
					t.Fatal(got)
				}
				check[stableEvidence](t, s, stableURL+fmt.Sprint(n), nil)
			})
		}
	}
}

// A damaged run must never read as "that change did not commit".
func TestIndexedDamage(t *testing.T) {
	s := agedIndex(t, 2*runBase+3)
	name := filepath.Join(s.root, s.state.Pages[1].Hash)
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	for at := range raw { // damage each block, one byte of the key or answer
		if at%(fenceCount*recordSize/3) == 0 {
			raw[at] ^= 1
		}
	}
	if err := os.WriteFile(name, raw, 0600); err != nil {
		t.Fatal(err)
	}
	rev := s.Status().Revision
	expectFailure(t, s, mutations+"/change-300", nil, "EIO")
	expectFailure(t, s, mutations, change(300), "EIO")
	expectFailure(t, s, mutations+"/never", nil, "EIO")
	expectFailure(t, s, mutations, mutation("new", rev, Operation{Kind: "unlink", Path: "/file"}), "EIO")
	if err := s.stableLocked(context.Background()); !errors.Is(err, corrupt) {
		t.Fatal(err)
	}
	if s.Status().Revision != rev {
		t.Fatal("published over damage")
	}
	s.Close()
	if _, err := OpenExisting(s.root, indexQuota); !errors.Is(err, corrupt) {
		t.Fatal(err)
	}
}

func TestIndexedBadManifest(t *testing.T) {
	s := agedIndex(t, 2*runBase+1)
	a, b := s.state.Pages[0], s.state.Pages[1]
	for i, pages := range [][]receiptPage{nil, {a}, {b, a}, {a, a}, {a, {b.Hash, b.Size - recordSize}}, {a, b, b}} {
		c := s.state
		c.Pages = pages
		if err := (&Store{root: s.root, state: c}).loadRuns(); !errors.Is(err, corrupt) {
			t.Fatal(i, err)
		}
	}
	c := s.state
	c.Receipts = map[string]Receipt{"x": {1, digest(nil), "x"}}
	if err := (&Store{root: s.root, state: c}).loadRuns(); !errors.Is(err, corrupt) {
		t.Fatal(err)
	}
}

// Kill the writer process at arbitrary points. Every change it acknowledged
// must still be there, and at most one unacknowledged change may be.
func TestIndexedKill(t *testing.T) {
	if root := os.Getenv("VOLUMI_TEST_KILL_ROOT"); root != "" {
		s, err := OpenExisting(root, indexQuota)
		if err != nil {
			t.Fatal(err)
		}
		for i := s.Status().Revision; ; i++ {
			check[Receipt](t, s, mutations, change(i))
			fmt.Printf("ack %d\n", i)
		}
	}
	s := agedIndex(t, runBase*runFanout-152) // where change 1 left /other in place
	acked := s.Status().Revision - 1
	s.Close()
	for round := range 8 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestIndexedKill$")
		cmd.Env = append(os.Environ(), "VOLUMI_TEST_KILL_ROOT="+s.root)
		seen := killAfter(t, cmd, 60+37*round, func(line string) {
			if _, err := fmt.Sscanf(line, "ack %d", &acked); err != nil {
				t.Fatal(line)
			}
		})
		if seen == 0 {
			t.Fatal("child made no progress")
		}
		r, err := OpenExisting(s.root, indexQuota)
		if err != nil {
			t.Fatal(err)
		}
		if rev := r.Status().Revision; rev != acked+1 && rev != acked+2 {
			t.Fatal("acknowledged", acked, "revision", rev)
		}
		for i := range acked + 1 {
			if got, ok, err := r.receipt(wantReceipt(i).ID); err != nil || !ok || got != wantReceipt(i) {
				t.Fatal(i, got, ok, err)
			}
		}
		r.Close()
	}
}

// The strict path: one change plus the barrier that certifies it, with a
// history of 60,000 changes and a tree of 3,000 files.
func BenchmarkAgedCommit(b *testing.B) {
	root := b.TempDir()
	old, err := Open(filepath.Join(root, "full"), indexQuota)
	if err != nil {
		b.Fatal(err)
	}
	c := old.state
	c.Revision, c.Next = 60000, 3003
	c.Receipts = make(map[string]Receipt)
	for i := range c.Revision {
		r := Receipt{i + 1, digest(fmt.Append(nil, i)), fmt.Sprintf("%032x", i)}
		c.Receipts[r.ID] = r
	}
	blobs := map[string][]byte{}
	for i := uint64(3); i < 3003; i++ {
		data := fmt.Append(nil, "file ", i%100)
		blobs[digest(data)] = data
		c.Live.Paths[fmt.Sprintf("/f%d", i)] = i
		c.Live.Nodes[i] = Entry{Inode: i, Kind: "file", Mode: 0600, Size: int64(len(data)), Version: 1, Links: 1, Hash: digest(data), Xattrs: map[string][]byte{}}
	}
	previous := c.Live
	c.Previous = &previous
	if err := old.publish(c, blobs, nil, nil); err != nil {
		b.Fatal(err)
	}
	if err := old.Close(); err != nil {
		b.Fatal(err)
	}
	if old, err = OpenExisting(old.root, indexQuota); err != nil {
		b.Fatal(err)
	}
	journal, err := CopyToJournal(old, filepath.Join(root, "journal"))
	if err != nil {
		b.Fatal(err)
	}
	indexed, err := CopyToIndexed(old, filepath.Join(root, "indexed"))
	if err != nil {
		b.Fatal(err)
	}
	for _, s := range []*Store{old, journal, indexed} {
		defer s.Close()
		b.Run(fmt.Sprintf("format=%d", s.state.Format), func(b *testing.B) {
			for range b.N {
				rev := s.Status().Revision
				op := Operation{Kind: "replace", Path: fmt.Sprintf("/f%d", 3+rev%3000), Data: fmt.Append(nil, rev)}
				w := httptest.NewRecorder()
				r := httptest.NewRequest("POST", "/v1/stable-mutations", bytes.NewReader(mutation(fmt.Sprintf("%032x", rev), rev, op)))
				r.Header.Set("X-Volumi-Hold", "synthetic")
				if s.ServeHTTP(w, r); w.Code != 200 {
					b.Fatal(w.Code, w.Body)
				}
			}
			b.ReportMetric(float64(s.catalogSize), "catalog-B")
		})
	}
}

// killAfter runs a writer and kills it once it printed n lines.
func killAfter(t *testing.T, cmd *exec.Cmd, n int, line func(string)) (seen int) {
	t.Helper()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for lines := bufio.NewScanner(out); lines.Scan(); {
		line(lines.Text())
		if seen++; seen == n {
			cmd.Process.Kill()
		}
	}
	cmd.Wait()
	return seen
}
