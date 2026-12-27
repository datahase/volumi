package drive

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var formats = map[string]func(string, int64) (*Store, error){
	"plain": Open, "paged": CreatePaged, "journal": CreateJournal, "indexed": CreateIndexed,
}

func sized(t *testing.T, format string, quota int64) *Store {
	t.Helper()
	s, err := formats[format](filepath.Join(t.TempDir(), "store"), quota)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// try reports whether the server took the change. Anything but success and
// "full" fails the test, and a refusal must leave no trace.
func try(t *testing.T, s *Store, ops ...Operation) bool {
	t.Helper()
	return tryAs(t, s, true, ops...)
}

// tryAs reaches the hard limits with accepted changes. Without, new files stop
// before them.
func tryAs(t *testing.T, s *Store, accepted bool, ops ...Operation) bool {
	t.Helper()
	rev := s.Status().Revision
	r := httptest.NewRequest("POST", mutations, bytes.NewReader(mutation(fmt.Sprint("m", rev), rev, ops...)))
	if accepted {
		r.Header.Set(AcceptedHeader, "1")
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code == 507 {
		if s.Status().Revision != rev {
			t.Fatal("refused and applied")
		}
		return false
	}
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	return true
}

// However a drive gets full, by new files, by overwriting or by appending, the
// Trash still works then, and after it every name can be deleted.
func TestFullDriveKeepsRoomToTidyAndDelete(t *testing.T) {
	for format := range formats {
		for _, names := range []int{60, 1500} { // without and with a baseline
			if testing.Short() && names > 1000 {
				continue
			}
			for _, how := range []string{"create", "overwrite", "append"} {
				t.Run(fmt.Sprint(format, "/", names, "/", how), func(t *testing.T) {
					t.Parallel()
					quota := int64(48 << 20)
					if names < 100 {
						quota /= 3
					}
					s := sized(t, format, quota)
					live := []string{}
					for len(live) < names {
						var ops []Operation
						for range 60 {
							live = append(live, fmt.Sprintf("/a folder's worth of names/file-%d", len(live)))
							ops = append(ops, Operation{Kind: "create", Path: live[len(live)-1], Data: block(int64(len(live)), 100)})
						}
						if len(live) == 60 {
							next(t, s, Operation{Kind: "mkdir", Path: "/a folder's worth of names", Mode: 0700})
							// What a delete has to repeat in the journal formats.
							next(t, s, Operation{Kind: "setxattr", Path: "/a folder's worth of names", Key: "k", Data: block(9, 2000)})
						}
						next(t, s, ops...)
					}
					next(t, s, Operation{Kind: "create", Path: "/big"})
					seed, at := int64(1e6), int64(0)
					for size := 2 << 20; size >= 512; {
						seed++
						op := Operation{Kind: "write", Path: "/big", Data: block(seed, size)}
						switch how {
						case "create":
							op = Operation{Kind: "create", Path: fmt.Sprint("/fill-", seed), Data: op.Data}
						case "append":
							op.Offset = at
						}
						if !try(t, s, op) {
							size /= 2
							continue
						}
						at += int64(size)
						if how == "create" {
							live = append(live, op.Path)
						}
						if at > 512<<20 { // a format that reclaims never gets full by overwriting
							break
						}
					}
					if how != "overwrite" || format != "indexed" {
						// Near the end of a big file a new small one still fits.
						for size := 64 << 10; size >= 512; {
							seed++
							name := fmt.Sprint("/top-", seed)
							if try(t, s, Operation{Kind: "create", Path: name, Data: block(seed, size)}) {
								live = append(live, name)
							} else {
								size /= 2
							}
						}
						for _, ops := range [][]Operation{
							{{Kind: "unlink", Path: live[0]}, {Kind: "create", Path: "/x", Data: block(7, 4096)}},
							{{Kind: "chmod", Path: live[0], Mode: 0600}, {Kind: "write", Path: "/big", Data: block(8, 4096)}},
							{{Kind: "write", Path: "/big", Offset: 3, Data: block(8, 4096)}},
							{{Kind: "truncate", Path: "/big", Size: MaxFile}},
						} {
							if try(t, s, ops...) {
								t.Fatal("growth took the reserve", ops[len(ops)-1].Kind)
							}
						}
						if left := *check[volumeStatus](t, s, "/v1/status", nil).WritableBytes; left != 0 {
							t.Fatal("a full drive shows free space", left)
						}
					}
					s = reopenQuota(t, s)
					rev := s.Status().Revision
					ask, _ := json.Marshal(trashRequest{ID: "bin", ExpectedRevision: rev, Paths: live[:2]})
					r := check[Receipt](t, s, "/v1/trash", ask)
					bin := trashPrefix + digest([]byte("bin"))[:32]
					if r.Revision != rev+1 {
						t.Fatal(r)
					}
					next(t, s, Operation{Kind: "rename", Path: live[2], To: live[2] + "-moved"})
					live[2] += "-moved"
					next(t, s, Operation{Kind: "truncate", Path: "/big", Size: 0})
					// Tidying ends too, before it touches what deletes need.
					for i := uint32(0); i < 3000 && try(t, s, Operation{Kind: "chmod", Path: "/big", Mode: 0600 + i%2}); i++ {
					}
					for _, name := range live[2:] {
						next(t, s, Operation{Kind: "unlink", Path: name})
					}
					var rest []Operation
					for i, name := range live[:2] {
						rest = append(rest, Operation{Kind: "unlink", Path: bin + "/" + filepath.Base(name)})
						next(t, s, rest[i])
					}
					next(t, s, Operation{Kind: "rmdir", Path: bin}, Operation{Kind: "unlink", Path: "/big"}, Operation{Kind: "rmdir", Path: "/a folder's worth of names"})
					s = reopenQuota(t, s)
					diskUse(t, s)
				})
			}
		}
	}
}

// At the exact point where tidying ends, what is left pays for every delete,
// also of long names, linked files and names in folders with big attributes.
func TestReserveCoversEveryDelete(t *testing.T) {
	for format := range formats {
		for _, names := range []int{60, 1500} {
			if testing.Short() && names > 100 {
				continue
			}
			t.Run(fmt.Sprint(format, "/", names), func(t *testing.T) {
				t.Parallel()
				s := sized(t, format, 256<<20)
				dir := "/" + strings.Repeat("long <name> ", 20)
				next(t, s, Operation{Kind: "mkdir", Path: dir, Mode: 0700}, Operation{Kind: "setxattr", Path: dir, Key: "k", Data: block(1, 5000)},
					Operation{Kind: "create", Path: "/big", Data: block(2, 4<<20)}, Operation{Kind: "link", Path: "/big", To: "/big2"}, Operation{Kind: "link", Path: "/big", To: "/big3"})
				live := []string{"/big", "/big3", "/big2"}
				for len(live) < names {
					var ops []Operation
					for range 60 {
						live = append(live, fmt.Sprint(dir, "/", len(live)))
						ops = append(ops, Operation{Kind: "create", Path: live[len(live)-1], Data: block(int64(len(live)), 50)})
					}
					next(t, s, ops...)
				}
				s = reopenQuota(t, s)
				s.used = s.state.Quota - s.reserve(s.state, s.catalogSize, s.baseSize)
				s.nextSweep = time.Now().Add(time.Hour)
				if try(t, s, Operation{Kind: "chmod", Path: "/big", Mode: 0600}) {
					t.Fatal("tidying took the reserve")
				}
				before := s.state.Quota - s.used
				for _, name := range live {
					next(t, s, Operation{Kind: "unlink", Path: name})
				}
				next(t, s, Operation{Kind: "rmdir", Path: dir})
				t.Logf("reserve=%d unused=%d", before, s.state.Quota-s.used)
			})
		}
	}
}

// The journal formats carry the reserve along instead of counting every name.
// It must never be less than a count, or growth could take what deletes need.
func TestReserveBoundNeverTooLow(t *testing.T) {
	s := sized(t, "journal", 64<<20)
	r := rand.New(rand.NewSource(3))
	next(t, s, Operation{Kind: "mkdir", Path: "/d", Mode: 0700}, Operation{Kind: "create", Path: "/d/0"})
	names, counted := []string{"/d/0"}, 0
	for i := 1; i < 600; i++ {
		p := names[r.Intn(len(names))]
		var op Operation
		switch k := r.Intn(12); {
		case k < 4:
			op = Operation{Kind: "create", Path: fmt.Sprint("/d/", strings.Repeat("x", r.Intn(200)), i)}
			names = append(names, op.Path)
		case k < 6:
			op = Operation{Kind: "write", Path: p, Offset: int64(r.Intn(90000)), Data: block(int64(i), 3000)}
		case k == 6:
			op = Operation{Kind: "setxattr", Path: "/d", Key: fmt.Sprint(r.Intn(9)), Data: block(int64(i), r.Intn(3000))}
		case k == 7:
			op = Operation{Kind: "link", Path: p, To: fmt.Sprint("/d/link", i)}
			names = append(names, op.To)
		case k == 8 && len(names) > 1:
			op = Operation{Kind: "unlink", Path: p}
			names = slices.DeleteFunc(names, func(n string) bool { return n == p })
		default:
			op = Operation{Kind: "chmod", Path: p, Mode: 0600 + uint32(i%2)}
		}
		if !try(t, s, op) {
			t.Fatal(i)
		}
		if want := ledgerReserve(s.state); !s.deletes.known || s.deletes.revision != s.state.Revision || s.deletes.bytes < want {
			t.Fatal(i, op.Kind, s.deletes, want)
		}
		if s.deletes.exact {
			counted++
		}
	}
	if counted > 300 {
		t.Fatal("counted for nearly every change", counted)
	}
}

// The older formats end after a fixed number of changes. Growth ends first,
// then tidying, and deletes go on to the last one.
func TestChangeLimitKeepsDeletes(t *testing.T) {
	at := func(n int) *Store {
		s := aged(t, uint64(n))
		return s
	}
	grow := Operation{Kind: "create", Path: "/new"}
	tidy := Operation{Kind: "chmod", Path: "/other", Mode: 0600}
	remove := Operation{Kind: "unlink", Path: "/other"}
	for _, c := range []struct {
		n                  int
		grow, tidy, remove bool
	}{
		{maxReceipts - spareChanges - 1, true, true, true},
		{maxReceipts - spareChanges, false, true, true},
		{maxReceipts - spareChanges/2, false, false, true},
		{maxReceipts - 1, false, false, true},
		{maxReceipts, false, false, false},
	} {
		s := at(c.n)
		w := check[volumeStatus](t, s, "/v1/status?room=1", nil)
		if *w.ChangesLeft != max(0, maxReceipts-spareChanges-c.n) || *w.RemovalsLeft != maxReceipts-c.n || (*w.WritableBytes > 0) != c.grow {
			t.Fatal(c.n, *w.ChangesLeft, *w.RemovalsLeft, *w.WritableBytes)
		}
		for want, op := range map[*bool]Operation{&c.grow: grow, &c.tidy: tidy, &c.remove: remove} {
			s := at(c.n)
			if try(t, s, op) != *want {
				t.Fatal(c.n, op.Kind)
			}
		}
	}
}
