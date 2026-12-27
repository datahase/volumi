package nfs3

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// A local-first drive is filled again and again with random writes, renames
// and deletes. The server must never refuse a change that was already saved
// on this Mac: that change could not be dropped, and would hold back every
// later one, also the deletes that make space. The user gets "disk full"
// instead, before anything is accepted, and can delete and go on. That is also
// so for a write that waits for its COMMIT: macOS would hide a refusal there.
func TestLocalFirstFullDrive(t *testing.T) {
	formats := map[string]func(string, int64) (*drive.Store, error){"indexed": drive.CreateIndexed, "journal": drive.CreateJournal, "paged": drive.CreatePaged, "plain": drive.Open}
	for name, create := range formats {
		for _, large := range []bool{false, true} {
			if testing.Short() && !large && (name == "paged" || name == "plain") {
				continue // a minute each
			}
			t.Run(fmt.Sprint(name, "/large=", large), func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				dir, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				os.Chmod(dir, 0700)
				quota := int64(3 << 20) // small files fill it with metadata
				if large {
					quota = 12 << 20
				}
				store, err := create(filepath.Join(dir, "store"), quota)
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				var refused atomic.Int32
				held := heldStore(store, new(atomic.Bool))
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "mutations") && r.Header.Get(drive.AcceptedHeader) != "1" {
						t.Error("a saved change was sent as a new one")
					}
					held.ServeHTTP(&spy{w, &refused}, r)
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
				rng := rand.New(rand.NewSource(5))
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
				content := map[string][]byte{}
				var names []string
				commit := func() { // finds room for all that was accepted
					t.Helper()
					for _, name := range names {
						f, _ := call(Request{Proc: 3, Handle: root, Name: name})
						if _, code := call(Request{Proc: 21, Handle: f.Handle}); code != 0 {
							t.Fatal("commit", name, code)
						}
					}
				}
				fulls, removed, denied := 0, 0, 0
				for i := 0; fulls < 4 && i < 2500; i++ {
					switch k := rng.Intn(10); {
					case k < 6 || len(names) < 4:
						n := 1 + rng.Intn(3000)
						if large {
							n = 1 + rng.Intn(300000)
						}
						data := make([]byte, n)
						rng.Read(data)
						name := fmt.Sprint("f", i)
						out, code := call(Request{Proc: 8, Handle: root, Name: name})
						if code == 0 {
							names = append(names, name)
							content[name] = nil
							if _, code = call(Request{Proc: 7, Handle: out.Handle, Stability: uint32(rng.Intn(2) * 2), Count: uint32(n), Data: data}); code == 0 {
								content[name] = data
							}
						}
						if code == 0 {
							continue
						}
						if code != 28 {
							t.Fatal(i, code, set.Status())
						}
						// Full. Everything accepted reaches the server, and deletes work.
						fulls++
						commit()
						if c := set.Capacity(); c.Quota-c.Used > quota/2 {
							t.Fatal("full with free space", c)
						}
						for range len(names) * 3 / 4 {
							j := rng.Intn(len(names))
							if _, code := call(Request{Proc: 12, Handle: root, Name: names[j]}); code == 28 && name != "indexed" {
								denied++ // these formats free nothing, and say so
								break
							} else if code != 0 {
								t.Fatal("delete", code, set.Status())
							}
							delete(content, names[j])
							names = slices.Delete(names, j, j+1)
							removed++
						}
					case k < 8: // rewrite in the middle
						name := names[rng.Intn(len(names))]
						old := content[name]
						data := make([]byte, 1+rng.Intn(500))
						off := rng.Intn(len(old) + 1)
						f, _ := call(Request{Proc: 3, Handle: root, Name: name})
						if _, code := call(Request{Proc: 7, Handle: f.Handle, Offset: uint64(off), Stability: uint32(rng.Intn(2) * 2), Count: uint32(len(data)), Data: data}); code == 0 {
							next := append(slices.Clone(old), make([]byte, max(0, off+len(data)-len(old)))...)
							copy(next[off:], data)
							content[name] = next
						} else if code != 28 {
							t.Fatal(code)
						}
					default:
						j := rng.Intn(len(names))
						to := fmt.Sprint(names[j], "r")
						if _, code := call(Request{Proc: 14, Handle: root, Name: names[j], Other: root, NewName: to}); code == 0 {
							content[to] = content[names[j]]
							delete(content, names[j])
							names[j] = to
						} else if code != 28 {
							t.Fatal(code)
						}
					}
				}
				commit()
				if b.Unsaved() != 0 || b.held != 0 || b.frames != 0 {
					t.Fatal("left over", b.Unsaved(), b.held, b.frames)
				}
				wait, done := context.WithTimeout(ctx, 20*time.Second)
				defer done()
				if err := set.WaitVerified(wait, set.Staged()); err != nil || refused.Load() != 0 {
					t.Fatal("the server refused a saved change", err, refused.Load(), set.Status())
				}
				if fulls == 0 || name == "indexed" && fulls < 4 {
					t.Fatal("never filled", fulls)
				}
				// A second Mac-side start reads everything back from the server.
				if err := set.Close(); err != nil {
					t.Fatal(err)
				}
				again, err := bridge.OpenWorkingSet(ctx, api.URL, "synthetic", strings.Repeat("ab", 32), filepath.Join(dir, "journal"))
				if err != nil {
					t.Fatal(err)
				}
				defer again.Close()
				if list := again.List("/"); len(list) != len(content) {
					t.Fatal("names", len(list), len(content))
				}
				for name, want := range content {
					if err := again.Fetch(ctx, "/"+name); err != nil {
						t.Fatal(err)
					}
					if got, _, _, err := again.Local("/" + name); err != nil || string(got) != string(want) {
						t.Fatal(name, err, len(got), len(want))
					}
				}
				t.Logf("full %d times, %d deletes, %d refused deletes, status %+v", fulls, removed, denied, store.Status())
			})
		}
	}
}

// spy counts "no space" answers to changes.
type spy struct {
	http.ResponseWriter
	refused *atomic.Int32
}

func (s *spy) WriteHeader(code int) {
	if code == http.StatusInsufficientStorage {
		s.refused.Add(1)
	}
	s.ResponseWriter.WriteHeader(code)
}
