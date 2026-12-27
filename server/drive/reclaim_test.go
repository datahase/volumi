package drive

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func smallIndexed(t *testing.T, quota int64) *Store {
	t.Helper()
	s, err := CreateIndexed(filepath.Join(t.TempDir(), "store"), quota)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func reopenQuota(t *testing.T, s *Store) *Store {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenExisting(s.root, s.state.Quota)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func next(t *testing.T, s *Store, ops ...Operation) {
	t.Helper()
	rev := s.Status().Revision
	check[Receipt](t, s, mutations, mutation(fmt.Sprint("m", rev), rev, ops...))
}

func block(seed int64, size int) []byte {
	data := make([]byte, size)
	rand.New(rand.NewSource(seed)).Read(data)
	return data
}

func diskUse(t *testing.T, s *Store) {
	t.Helper()
	if _, used := migrationFiles(t, s.root); used != s.used || used > s.state.Quota {
		t.Fatal("accounting", used, s.used, s.state.Quota)
	}
}

// Fill a drive until it refuses, for trees with and without a baseline and
// just before a receipt merge. Then remove every name, one change each, with
// reopens. Afterwards the space is usable again.
func TestFullDriveCanBeEmptied(t *testing.T) {
	many := 3000 // enough to replace the baseline on the way down
	if testing.Short() {
		many = 1200
	}
	for _, files := range []int{20, many} {
		for _, payload := range []int{0, 200, 90000} {
			if files*payload > 100<<20 {
				continue
			}
			t.Run(fmt.Sprintf("files=%d/payload=%d", files, payload), func(t *testing.T) {
				t.Parallel()
				s := smallIndexed(t, 24<<20)
				var names []string
				for i := 0; i < files; i += 60 {
					var ops []Operation
					for j := i; j < min(files, i+60); j++ {
						name := fmt.Sprintf("/file-%d", j)
						names = append(names, name)
						ops = append(ops, Operation{Kind: "create", Path: name, Data: block(int64(j), payload)})
					}
					next(t, s, ops...)
				}
				// Fill the rest, large steps first.
				n := 0
				for size := 2 << 20; size >= 512; {
					name := fmt.Sprintf("/fill-%d", n)
					if !try(t, s, Operation{Kind: "create", Path: name, Data: block(int64(1e6+n), size)}) {
						size /= 2
					} else {
						names = append(names, name)
						n++
					}
				}
				rev := s.Status().Revision
				expectFailure(t, s, mutations, mutation("no", rev, Operation{Kind: "chmod", Path: names[0], Mode: 0600}, Operation{Kind: "create", Path: "/x", Data: block(5, 4096)}), full)
				s = reopenQuota(t, s)
				rand.New(rand.NewSource(1)).Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
				peak := int64(0)
				for i, name := range names {
					next(t, s, Operation{Kind: "unlink", Path: name})
					peak = max(peak, s.used)
					if i == len(names)/2 || i == len(names)-1 {
						s = reopenQuota(t, s)
						diskUse(t, s)
					}
				}
				next(t, s, Operation{Kind: "create", Path: "/a", Data: block(7, 3<<20)}, Operation{Kind: "create", Path: "/b", Data: block(8, 1<<20)})
				exact(t, s, "/b", block(8, 1<<20))
				s.nextSweep = time.Time{}
				next(t, s, Operation{Kind: "unlink", Path: "/a"})
				s.nextSweep = time.Time{}
				next(t, s, Operation{Kind: "unlink", Path: "/b"})
				s.nextSweep = time.Time{}
				next(t, s, Operation{Kind: "create", Path: "/c", Data: []byte("c")}, Operation{Kind: "truncate", Path: "/c", Size: 0})
				diskUse(t, s)
				t.Logf("names=%d peak=%d left=%d", len(names), peak, s.used)
				if s.used > 3<<20 {
					t.Fatal("kept", s.used)
				}
			})
		}
	}
}

// Content shared by hard links, equal files and equal blocks stays until the
// last name goes, and one change longer, for the previous tree.
func TestReclaimSharedContent(t *testing.T) {
	s := smallIndexed(t, 64<<20)
	part := block(1, blockSize)
	big := bytes.Join([][]byte{part, block(2, blockSize), part}, nil)
	next(t, s, Operation{Kind: "create", Path: "/big", Data: big}, Operation{Kind: "create", Path: "/part", Data: part}, Operation{Kind: "create", Path: "/same", Data: part}, Operation{Kind: "link", Path: "/part", To: "/link"})
	has := func(data []byte) bool { _, err := os.Stat(filepath.Join(s.root, digest(data))); return err == nil }
	step := func(ops ...Operation) {
		t.Helper()
		s.nextSweep = time.Time{}
		next(t, s, ops...)
		diskUse(t, s)
	}
	step(Operation{Kind: "unlink", Path: "/part"}, Operation{Kind: "unlink", Path: "/same"})
	step(Operation{Kind: "truncate", Path: "/big", Size: 2 * blockSize})
	exact(t, s, "/link", part)
	exact(t, s, "/big", big[:2*blockSize])
	step(Operation{Kind: "unlink", Path: "/big"})
	step(Operation{Kind: "rename", Path: "/link", To: "/kept"})
	exact(t, s, "/kept", part)
	if has(block(2, blockSize)) {
		t.Fatal("kept an unreachable block")
	}
	step(Operation{Kind: "unlink", Path: "/kept"})
	if !has(part) {
		t.Fatal("removed content of the previous tree")
	}
	step(Operation{Kind: "create", Path: "/kept", Data: part}) // back from the previous tree
	step(Operation{Kind: "unlink", Path: "/kept"})
	diskUse(t, reopenQuota(t, s))
}

// Every fault while reclaiming leaves the committed files whole and a store
// that opens. Unknown files are never touched.
func TestReclaimFaults(t *testing.T) {
	for _, stage := range []string{"reclaim-unlink", "reclaim-directory"} {
		for skip := range 3 {
			t.Run(fmt.Sprint(stage, skip), func(t *testing.T) {
				s := smallIndexed(t, 64<<20)
				keep := block(3, 100000)
				next(t, s, Operation{Kind: "create", Path: "/keep", Data: keep}, Operation{Kind: "create", Path: "/gone", Data: block(4, 100000)})
				s.nextSweep = time.Now().Add(time.Hour)
				next(t, s, Operation{Kind: "unlink", Path: "/gone"})
				next(t, s, Operation{Kind: "chmod", Path: "/keep", Mode: 0600})
				count := 0
				s.fault = func(point string) error {
					if point == stage {
						if count++; count > skip {
							return syscall.EIO
						}
					}
					return nil
				}
				err := s.reclaim()
				if stage == "reclaim-directory" && skip == 0 && !errors.Is(err, uncertain) {
					t.Fatal(err)
				}
				s = reopenQuota(t, s)
				diskUse(t, s)
				exact(t, s, "/keep", keep)
				if err := s.reclaim(); err != nil {
					t.Fatal(err)
				}
				diskUse(t, s)
				if s.used > 120000 {
					t.Fatal("kept", s.used)
				}
				exact(t, reopenQuota(t, s), "/keep", keep)
			})
		}
	}
	// Doubt about which catalog is on disk stops everything.
	s := smallIndexed(t, 64<<20)
	next(t, s, Operation{Kind: "create", Path: "/a", Data: block(3, 1000)})
	before, _ := migrationFiles(t, s.root)
	s.catalogHash = digest(nil)
	if err := s.reclaim(); !errors.Is(err, corrupt) {
		t.Fatal(err)
	}
	if after, _ := migrationFiles(t, s.root); len(after) != len(before) {
		t.Fatal("removed on doubt")
	}
}

// The older formats never lose a file.
func TestReclaimLeavesOldFormats(t *testing.T) {
	for _, create := range []func(string, int64) (*Store, error){Open, CreatePaged, CreateJournal} {
		s, err := create(filepath.Join(t.TempDir(), "old"), 64<<20)
		if err != nil {
			t.Fatal(err)
		}
		next(t, s, Operation{Kind: "create", Path: "/a", Data: block(3, 100000)})
		before, _ := migrationFiles(t, s.root)
		for range 3 {
			next(t, s, Operation{Kind: "replace", Path: "/a", Data: block(9, 10)})
		}
		if err := s.reclaim(); err != nil {
			t.Fatal(err)
		}
		after, _ := migrationFiles(t, s.root)
		for name := range before {
			if after[name] == "" {
				t.Fatal("removed", name)
			}
		}
		s.Close()
	}
}

// Kill a writer that keeps a small drive nearly full, so that it reclaims all
// the time. Every acknowledged file must be whole after each kill.
func TestReclaimKill(t *testing.T) {
	const quota = 3 << 20
	data := func(i uint64) []byte { return block(int64(i), 40000+int(i%5)*9000) }
	op := func(i uint64) Operation {
		return Operation{Kind: map[bool]string{true: "create", false: "replace"}[i < 12], Path: fmt.Sprintf("/f%d", i%12), Data: data(i)}
	}
	if root := os.Getenv("VOLUMI_TEST_RECLAIM_ROOT"); root != "" {
		s, err := OpenExisting(root, quota)
		if err != nil {
			t.Fatal(err)
		}
		for i := s.Status().Revision; ; i++ {
			check[Receipt](t, s, mutations, mutation(fmt.Sprint("m", i), i, op(i)))
			fmt.Printf("ack %d\n", i)
		}
	}
	s := smallIndexed(t, quota)
	s.Close()
	var acked uint64
	for round := range 12 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestReclaimKill$")
		cmd.Env = append(os.Environ(), "VOLUMI_TEST_RECLAIM_ROOT="+s.root)
		seen := killAfter(t, cmd, 40+round*13, func(line string) {
			if _, err := fmt.Sscanf(line, "ack %d", &acked); err != nil {
				t.Fatal(line)
			}
		})
		if seen < 40 {
			t.Fatal("child stopped early", seen)
		}
		r, err := OpenExisting(s.root, quota)
		if err != nil {
			t.Fatal(err)
		}
		rev := r.Status().Revision
		if rev != acked+1 && rev != acked+2 {
			t.Fatal("acknowledged", acked, "revision", rev)
		}
		for i := rev - 12; i < rev; i++ {
			exact(t, r, op(i).Path, data(i))
		}
		diskUse(t, r)
		r.Close()
	}
}
