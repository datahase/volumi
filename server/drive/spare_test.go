package drive

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSpareRoomScale(t *testing.T) {
	for _, c := range []struct{ quota, want int64 }{
		{0, 0}, {1 << 20, 64 << 10}, {64 << 20, 4 << 20}, {1 << 30, 64 << 20}, {5 << 30, 320 << 20},
		{32<<30 - 16, 2<<30 - 1}, {32 << 30, 2 << 30}, {1 << 40, 2 << 30},
	} {
		if got := SpareRoom(c.quota); got != c.want || got < min(64<<20, c.quota/16) {
			t.Fatal(c.quota, got, c.want)
		}
	}
}

// above is how far the drive is from its spare room, exactly. The reported free
// space is a little less, because it allows for temporary copies.
func above(s *Store) int64 {
	s.deletes.known = false
	return s.unused(s.state.Quota) - growing.keep(s.reserve(s.state, s.catalogSize, s.baseSize), margin(s.state.Quota, s.catalogSize, s.baseSize)) - SpareRoom(s.state.Quota)
}

// prepare leaves out what depends on the test machine.
func prepare(s *Store) {
	s.nextSweep = time.Now().Add(time.Hour)
	s.disk = func() *uint64 { return nil }
	if err := s.reclaim(); err != nil {
		panic(err)
	}
}

// report pretends that the drive holds so much that it reports left as free.
func report(s *Store, left int64) {
	prepare(s)
	for range 2 { // names are counted exactly only when little is left
		s.used += s.room() - SpareRoom(s.state.Quota) - left
	}
}

var quotas = []int64{8 << 20, 1 << 30, 5 << 30, 1 << 40}

// New files and files made longer in advance stop exactly at the spare room.
// Everything else goes on.
func TestSpareRoomBoundary(t *testing.T) {
	big := Operation{Kind: "create", Path: "/big", Data: block(1, 9000)}
	for format := range formats {
		for _, quota := range quotas {
			t.Run(fmt.Sprint(format, "/", quota), func(t *testing.T) {
				t.Parallel()
				s := sized(t, format, quota)
				next(t, s, big, Operation{Kind: "create", Path: "/old"}, Operation{Kind: "create", Path: "/gone"})
				used := s.used
				for _, c := range []struct {
					name string
					size int64
					op   Operation
				}{
					{"empty file", 0, Operation{Kind: "create", Path: "/new"}},
					{"file with data", 5000, Operation{Kind: "create", Path: "/new", Data: block(2, 5000)}},
					{"longer", 2 << 20, Operation{Kind: "truncate", Path: "/big", Size: 9000 + 2<<20}}, // costs far less than it announces,
				} {
					s.used = used
					prepare(s)
					s.used += above(s) - max(0, c.size-1)
					if tryAs(t, s, false, c.op) {
						t.Fatal("crossed the spare room:", c.name)
					}
					s.used = used
					report(s, c.size)
					if n := *check[volumeStatus](t, s, "/v1/status", nil).WritableBytes; n != c.size {
						t.Fatal("wrong free space", n, c.size)
					}
					before := s.used
					if !tryAs(t, s, false, c.op) {
						t.Fatal("refused although it was reported as free:", c.name)
					}
					if above(s) < 0 {
						t.Fatal("ended in the spare room:", c.name, above(s))
					}
					if c.name != "longer" {
						next(t, s, Operation{Kind: "unlink", Path: "/new"})
					}
					used += s.used - before
				}
				// A group counts as a whole, and changes nothing if refused.
				s.used = used
				prepare(s)
				s.used += above(s) - 9000
				if tryAs(t, s, false, Operation{Kind: "create", Path: "/g1", Data: block(3, 6000)}, Operation{Kind: "create", Path: "/g2", Data: block(4, 6000)}) {
					t.Fatal("a group crossed the spare room")
				}
				s.used += above(s)
				if tryAs(t, s, false, Operation{Kind: "unlink", Path: "/old"}, Operation{Kind: "create", Path: "/x"}) {
					t.Fatal("hidden behind a delete")
				}
				for _, op := range []Operation{
					{Kind: "write", Path: "/big", Offset: 49000, Data: block(5, 3000)}, // was open already
					{Kind: "replace", Path: "/big", Data: block(6, 3000)},
					{Kind: "truncate", Path: "/big", Size: 100},
					{Kind: "rename", Path: "/big", To: "/moved"},
					{Kind: "mkdir", Path: "/dir", Mode: 0700},
					{Kind: "chmod", Path: "/moved", Mode: 0600},
				} {
					if !tryAs(t, s, false, op) {
						t.Fatal("refused inside the spare room:", op.Kind)
					}
				}
				trash := fmt.Appendf(nil, `{"id":"bin","expectedRevision":%d,"paths":["/moved"]}`, s.Status().Revision)
				check[Receipt](t, s, "/v1/trash", trash)
				bin := trashPrefix + digest([]byte("bin"))[:32]
				back := fmt.Appendf(nil, `{"id":"back","expectedRevision":%d,"items":[{"path":%q}]}`, s.Status().Revision, bin+"/moved")
				check[Receipt](t, s, "/v1/trash/restore", back)
				if !tryAs(t, s, false, Operation{Kind: "unlink", Path: "/moved"}) {
					t.Fatal("delete")
				}
				// What a Mac has confirmed already must not wait here for ever.
				if !tryAs(t, s, true, Operation{Kind: "create", Path: "/accepted", Data: block(7, 3000)}) {
					t.Fatal("an accepted change was refused")
				}
			})
		}
	}
}

// The server's disk is shared with other programs. When it fills up, the drive
// is full too, whatever its quota says, and deletes still work.
func TestSpareRoomOnFullDisk(t *testing.T) {
	for format := range formats {
		for _, quota := range quotas {
			t.Run(fmt.Sprint(format, "/", quota), func(t *testing.T) {
				t.Parallel()
				s := sized(t, format, quota)
				next(t, s, Operation{Kind: "create", Path: "/a", Data: block(1, 9000)}, Operation{Kind: "create", Path: "/b"})
				s.nextSweep = time.Now().Add(time.Hour)
				free, known := uint64(quota)/2, true
				s.disk = func() *uint64 {
					if !known {
						return nil
					}
					n := free
					return &n
				}
				free = uint64(int64(free) - above(s))
				if tryAs(t, s, false, Operation{Kind: "create", Path: "/c"}) {
					t.Fatal("a new file took the disk's spare room")
				}
				st := check[volumeStatus](t, s, "/v1/status", nil)
				if *st.WritableBytes != 0 || *st.ServerAvailableBytes != free || st.Quota != quota || st.Quota-st.Used < quota/2 {
					t.Fatal("status mixes quota and disk", *st.WritableBytes, *st.ServerAvailableBytes)
				}
				edge := free
				free += 2 << 20
				if quota > 1<<30 && *check[volumeStatus](t, s, "/v1/status", nil).WritableBytes == 0 {
					t.Fatal("reports no space")
				}
				if !tryAs(t, s, false, Operation{Kind: "create", Path: "/c"}) {
					t.Fatal("refused with room")
				}
				free = edge
				if !tryAs(t, s, false, Operation{Kind: "write", Path: "/c", Data: block(2, 3000)}) {
					t.Fatal("an open file could not be finished")
				}
				// Only what deletes need is left, then nothing at all.
				free = uint64(s.reserve(s.state, s.catalogSize, s.baseSize))
				if tryAs(t, s, true, Operation{Kind: "write", Path: "/a", Data: block(3, 3000)}) {
					t.Fatal("growth took the disk space that deletes need")
				}
				if tryAs(t, s, true, Operation{Kind: "chmod", Path: "/a", Mode: 0600}) {
					t.Fatal("tidying took it")
				}
				free = 0
				if !tryAs(t, s, false, Operation{Kind: "unlink", Path: "/b"}) {
					t.Fatal("a delete was refused on an estimate")
				}
				known = false // then the quota alone decides
				if !tryAs(t, s, false, Operation{Kind: "create", Path: "/d"}) {
					t.Fatal("unknown disk space counted as none")
				}
			})
		}
	}
}

// Several Macs save at once. Together they stop at the spare room, because the
// server decides, and not what each of them read earlier.
func TestSpareRoomIsShared(t *testing.T) {
	for _, format := range []string{"journal", "indexed"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			s := sized(t, format, 40<<30)
			next(t, s, Operation{Kind: "create", Path: "/f"})
			prepare(s)
			s.used += above(s) - 1<<20
			var group sync.WaitGroup
			var mu sync.Mutex
			saved := 0
			for who := range 8 {
				group.Add(1)
				go func() {
					defer group.Done()
					for i := 0; ; {
						rev := s.Status().Revision
						body := mutation(fmt.Sprint(who, "-", i, "-", rev), rev, Operation{Kind: "create", Path: fmt.Sprint("/", who, "-", i), Data: block(int64(who*1000+i), 20000)})
						switch w := request(s, mutations, body); {
						case w.Code == 200:
							i++
							mu.Lock()
							saved++
							mu.Unlock()
						case w.Code == 507:
							return
						case !strings.Contains(w.Body.String(), "ESTALE"):
							t.Error(w.Code, w.Body)
							return
						}
					}
				}()
			}
			group.Wait()
			if left := above(s); left < 0 || saved < 20 || saved > 52 {
				t.Fatal("spare room", left, "saved", saved)
			}
		})
	}
}

// Only the exact header value lifts the spare room.
func TestAcceptedHeader(t *testing.T) {
	s := sized(t, "journal", 1<<30)
	next(t, s, Operation{Kind: "create", Path: "/f"})
	prepare(s)
	s.used += above(s)
	for _, v := range []string{"", "0", "true", "11"} {
		r := httptest.NewRequest("POST", mutations, strings.NewReader(string(mutation("m", 1, Operation{Kind: "create", Path: "/g"}))))
		r.Header.Set(AcceptedHeader, v)
		w := httptest.NewRecorder()
		if s.ServeHTTP(w, r); w.Code != 507 {
			t.Fatal(v, w.Code)
		}
	}
}
