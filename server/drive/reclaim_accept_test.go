package drive

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// allocated is what the drive takes on the real disk.
func allocated(t *testing.T, root string) (n int64) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err == nil && !info.IsDir() {
			n += info.Sys().(*syscall.Stat_t).Blocks * 512
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func reported(t *testing.T, s *Store) (n int64) {
	t.Helper()
	s.mu.Lock()
	s.nextSweep = time.Time{}
	s.mu.Unlock()
	st := check[volumeStatus](t, s, "/v1/status?room=1", nil)
	return max(0, *st.Room-SpareRoom(st.Quota))
}

// A drive that is filled and emptied again and again takes many times its size.
// What a delete frees is reported, can be written, and exists on the disk.
func TestReclaimedSpaceIsReusable(t *testing.T) {
	const quota, size = 32 << 20, 300 << 10
	s := smallIndexed(t, quota)
	live := map[string]int64{}
	written, seed := int64(0), int64(0)
	fill := func() (n int64) {
		t.Helper()
		for {
			seed++
			name := fmt.Sprint("/f", seed)
			if !tryAs(t, s, false, Operation{Kind: "create", Path: name, Data: block(seed, size)}) {
				return n
			}
			live[name] = seed
			n += size
		}
	}
	first := fill()
	written += first
	if first < quota*8/10 {
		t.Fatal("full too early", first)
	}
	var last int64
	for round := range 12 {
		freed := int64(0)
		for name := range live {
			if freed >= first/2 {
				break
			}
			next(t, s, Operation{Kind: "unlink", Path: name})
			delete(live, name)
			freed += size
		}
		next(t, s, Operation{Kind: "mkdir", Path: fmt.Sprint("/d", round), Mode: 0700}) // the previous tree lets go
		free := reported(t, s)
		if free < freed*95/100 || free > freed+4*size {
			t.Fatal("reports", free, "after deleting", freed)
		}
		if disk := allocated(t, s.root); disk > quota-freed+quota/16 {
			t.Fatal("still on the disk", disk, "freed", freed)
		}
		last = fill()
		written += last
		if last < free-size || last < freed*95/100 {
			t.Fatal("promised", free, "took", last)
		}
		if disk := allocated(t, s.root); disk > quota+quota/16 {
			t.Fatal("grew beyond the quota", disk)
		}
		if round%4 == 3 {
			s = reopenQuota(t, s)
		}
	}
	diskUse(t, s)
	for name, seed := range live {
		exact(t, s, name, block(seed, size))
	}
	if written < 5*quota {
		t.Fatal("too little", written)
	}
	t.Logf("quota %d MB, written %d MB, on disk %d MB", quota>>20, written>>20, allocated(t, s.root)>>20)
}

// Six writers and two readers share a drive that is nearly always full, and it
// reclaims all the time. Contents are often equal or linked, so that a block has
// several owners. Only what was confirmed is there, whole, and every
// confirmation is still known.
func TestReclaimWithConcurrentWriters(t *testing.T) {
	const quota = 6 << 20
	s := smallIndexed(t, quota)
	type receipt struct {
		body []byte
		want Receipt
	}
	var mu sync.Mutex
	receipts := []receipt{}
	models := make([]map[string]int64, 6)
	refused, sent := 0, int64(0)
	stop := make(chan struct{})
	var writers, readers sync.WaitGroup
	data := func(seed int64) []byte { return block(seed, 20000+int(seed%7)*9000) }
	for who := range models {
		models[who] = map[string]int64{}
		writers.Add(1)
		go func() {
			defer writers.Done()
			rng, model := rand.New(rand.NewSource(int64(who))), models[who]
			names := []string{}
			for i := range 260 {
				var op Operation
				seed := rng.Int63n(400) // shared by all, so contents repeat
				pick := ""
				if len(names) > 0 {
					pick = names[rng.Intn(len(names))]
				}
				fresh := fmt.Sprintf("/w%d-%d", who, i)
				switch k := rng.Intn(10); {
				case pick == "" || k < 4:
					op = Operation{Kind: "create", Path: fresh, Data: data(seed)}
				case k < 6:
					op = Operation{Kind: "replace", Path: pick, Data: data(seed)}
				case k < 7:
					op = Operation{Kind: "rename", Path: pick, To: fresh}
				default:
					op = Operation{Kind: "unlink", Path: pick}
				}
				for try := 0; ; try++ {
					rev := s.Status().Revision
					body := mutation(fmt.Sprintf("w%d-%d-%d", who, i, try), rev, op)
					w := request(s, mutations, body)
					if w.Code == 409 && strings.Contains(w.Body.String(), "ESTALE") {
						continue
					}
					if w.Code == 507 && op.Kind != "unlink" {
						mu.Lock()
						refused++
						mu.Unlock()
						if len(names) > 0 { // make room
							op = Operation{Kind: "unlink", Path: pick}
							continue
						}
						break
					}
					var got Receipt
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
						t.Error(op.Kind, w.Code, w.Body)
						return
					}
					mu.Lock()
					receipts = append(receipts, receipt{body, got})
					sent += int64(len(op.Data))
					mu.Unlock()
					switch op.Kind {
					case "create", "replace":
						if _, ok := model[op.Path]; !ok {
							names = append(names, op.Path)
						}
						model[op.Path] = seed
					default:
						if op.Kind == "rename" {
							model[op.To] = model[op.Path]
							names = append(names, op.To)
						}
						delete(model, op.Path)
						for j, n := range names {
							if n == op.Path {
								names = append(names[:j], names[j+1:]...)
								break
							}
						}
					}
					break
				}
			}
		}()
	}
	reads := 0
	for who := range 2 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			rng := rand.New(rand.NewSource(int64(100 + who)))
			for {
				select {
				case <-stop:
					return
				default:
				}
				w := request(s, "/v1/list?path=/", nil)
				var page struct{ Entries []Entry }
				if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Entries) == 0 {
					continue
				}
				e := page.Entries[rng.Intn(len(page.Entries))]
				w = request(s, fmt.Sprintf("/v1/read?path=%s&inode=%d&version=%d&offset=0&length=%d", e.Path, e.Inode, e.Version, e.Size), nil)
				if w.Code == 404 || w.Code == 409 {
					continue // changed since the listing
				}
				var got struct{ Data string }
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
					t.Error("read", w.Code, w.Body)
					return
				}
				raw, _ := base64.StdEncoding.DecodeString(got.Data)
				if digest(raw) != e.Hash {
					t.Error("read other content than was listed")
					return
				}
				mu.Lock()
				reads++
				mu.Unlock()
			}
		}()
	}
	writers.Wait()
	close(stop)
	readers.Wait()
	if t.Failed() {
		return
	}
	verify := func() {
		t.Helper()
		total := 0
		for _, model := range models {
			for name, seed := range model {
				exact(t, s, name, data(seed))
				total++
			}
		}
		if n := len(s.state.Live.Paths) - 1; n != total {
			t.Fatal("names", n, "want", total)
		}
		before := s.Status()
		for _, r := range receipts {
			if got := check[Receipt](t, s, mutations, r.body); got != r.want {
				t.Fatal("receipt", got, r.want)
			}
		}
		if s.Status() != before {
			t.Fatal("a repeated change ran again")
		}
		diskUse(t, s)
	}
	verify()
	s = reopenQuota(t, s)
	verify()
	if refused < 20 || reads < 20 || sent < 4*quota {
		t.Fatal("the test did not reach its cases", refused, reads, sent)
	}
	t.Logf("%d changes, %d refused, %d reads, %d MB sent into %d MB", len(receipts), refused, reads, sent>>20, quota>>20)
}

// The process dies by SIGKILL at every step of the change that merges the
// receipts and then reclaims the old ones, together with deleted content. The
// next start has the change whole or not at all, every file and receipt, and
// after the next sweep exactly the space of a run without a crash.
func TestReclaimKillAtCompaction(t *testing.T) {
	keep, gone, last := block(1, 200000), block(2, 700000), block(3, 90000)
	if root := os.Getenv("VOLUMI_TEST_COMPACT_ROOT"); root != "" {
		s, err := OpenExisting(root, indexQuota)
		if err != nil {
			t.Fatal(err)
		}
		var skip int
		var step string
		fmt.Sscan(os.Getenv("VOLUMI_TEST_COMPACT_STEP"), &step, &skip)
		s.fault = func(point string) error {
			if point == step {
				if skip--; skip < 0 {
					syscall.Kill(os.Getpid(), syscall.SIGKILL)
					select {}
				}
			}
			return nil
		}
		body, _ := os.ReadFile(root + ".end")
		check[Receipt](t, s, mutations, body)
		fmt.Println("finished")
		return
	}
	sizes := []uint64{runBase, runBase * runFanout}
	if !testing.Short() {
		sizes = append(sizes, runMax)
	}
	for _, n := range sizes {
		seed := agedIndex(t, n-3)
		seed.nextSweep = time.Now().Add(time.Hour)
		at := n - 3
		for _, op := range []Operation{{Kind: "create", Path: "/keep", Data: keep}, {Kind: "create", Path: "/gone", Data: gone}} {
			check[Receipt](t, seed, mutations, mutation(fmt.Sprint("m", at), at, op))
			at++
		}
		// The last change replaces /gone. Its old blocks stay for one change more,
		// so give the sweep something of its own as well.
		orphan := block(4, 50000)
		if err := os.WriteFile(filepath.Join(seed.root, digest(orphan)), orphan, 0600); err != nil {
			t.Fatal(err)
		}
		if err := seed.Close(); err != nil {
			t.Fatal(err)
		}
		end := mutation("end", n-1, Operation{Kind: "unlink", Path: "/gone"}, Operation{Kind: "create", Path: "/last", Data: last})
		want := Receipt{n, digest(end), "end"}
		run := func(t *testing.T, step string) (*Store, bool) {
			dir := filepath.Join(t.TempDir(), "store")
			if err := os.CopyFS(dir, os.DirFS(seed.root)); err != nil {
				t.Fatal(err)
			}
			if err := exec.Command("chmod", "-R", "go=", dir).Run(); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dir+".end", end, 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestReclaimKillAtCompaction$")
			cmd.Env = append(os.Environ(), "VOLUMI_TEST_COMPACT_ROOT="+dir, "VOLUMI_TEST_COMPACT_STEP="+step)
			out, err := cmd.CombinedOutput()
			finished := bytes.Contains(out, []byte("finished"))
			if status, _ := cmd.ProcessState.Sys().(syscall.WaitStatus); !finished && (!status.Signaled() || status.Signal() != syscall.SIGKILL) {
				t.Fatal(err, string(out))
			}
			s, err := OpenExisting(dir, indexQuota)
			if err != nil {
				t.Fatal("does not open after the kill", err)
			}
			t.Cleanup(func() { s.Close() })
			return s, finished
		}
		settle := func(t *testing.T, s *Store) (int64, int64) {
			t.Helper()
			for range 2 { // a repeated request settles it, however often
				if got := check[Receipt](t, s, mutations, end); got != want {
					t.Fatal(got)
				}
			}
			if s.state.Revision != n || len(s.state.Pages) != 1 || runRecords(s.state.Pages[0]) != n {
				t.Fatal("not merged", s.state.Revision, len(s.state.Pages))
			}
			exact(t, s, "/keep", keep)
			exact(t, s, "/last", last)
			expectFailure(t, s, "/v1/stat?path=/gone", nil, missing)
			s = openIndexed(t, s)
			for i := range n - 3 {
				if got, ok, err := s.receipt(wantReceipt(i).ID); err != nil || !ok || got != wantReceipt(i) {
					t.Fatal(i, got, ok, err)
				}
			}
			next(t, s, Operation{Kind: "replace", Path: "/keep", Data: keep}) // a sweep follows only what can free content
			free := reported(t, s)
			diskUse(t, s)
			if _, err := os.Stat(filepath.Join(s.root, digest(orphan))); err == nil {
				t.Fatal("garbage stayed")
			}
			return free, s.used
		}
		s, finished := run(t, "none 0")
		if !finished {
			t.Fatal("the control was killed")
		}
		free, used := settle(t, s)
		for _, step := range []string{"blob-sync 0", "blob-rename 1", "blob-directory 2", "catalog-sync 0", "catalog-rename 0", "catalog-directory 0", "reclaim-unlink 0", "reclaim-unlink 1", "reclaim-directory 0"} {
			if n == runBase && step == "reclaim-unlink 1" {
				continue // there is no older run to remove yet
			}
			t.Run(fmt.Sprint(n, "/", step), func(t *testing.T) {
				s, finished := run(t, step)
				if finished {
					t.Fatal("this step never came")
				}
				committed := strings.HasPrefix(step, "reclaim") || step == "catalog-directory 0"
				if got := s.Status().Revision; got != n && got != n-1 || (got == n) != committed {
					t.Fatal("revision", got, "of", n)
				}
				if f, u := settle(t, s); f != free || u != used {
					t.Fatal("free", f, "used", u, "without a crash", free, used)
				}
			})
		}
	}
}
