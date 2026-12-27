package drive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func journalFixture(t *testing.T) *Store {
	t.Helper()
	s, err := CreateJournal(filepath.Join(t.TempDir(), "store"), fixtureQuota)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func TestLedgerRestart(t *testing.T) {
	s := journalFixture(t)
	payload := bytes.Repeat([]byte("0123456789"), 8800)
	ops := []Operation{
		{Kind: "mkdir", Path: "/d"},
		{Kind: "create", Path: "/d/a", Data: payload},
		{Kind: "link", Path: "/d/a", To: "/hard"},
		{Kind: "symlink", Path: "/sym", Target: "hard"},
		{Kind: "write", Path: "/hard", Data: []byte("x"), Offset: 123},
		{Kind: "rename", Path: "/d/a", To: "/b"},
		{Kind: "unlink", Path: "/hard"},
		{Kind: "create", Path: "/c", Data: []byte{}},
		{Kind: "create", Path: "/e", Data: []byte("duplicate")},
		{Kind: "create", Path: "/f", Data: []byte("duplicate")},
	}
	var bodies [][]byte
	var receipts []Receipt
	for i, op := range ops {
		body := mutation(fmt.Sprint(i), uint64(i), op)
		receipts = append(receipts, check[Receipt](t, s, mutations, body))
		bodies = append(bodies, body)
		old := s.Status()
		if err := s.VerifyStable(context.Background(), old.Revision); err != nil {
			t.Fatal(i, err)
		}
		s = reopen(t, s)
		if s.Status() != old {
			t.Fatal(i, old, s.Status())
		}
	}
	payload[123] = 'x'
	exact(t, s, "/b", payload)
	exact(t, s, "/c", nil)
	for i, body := range bodies {
		if got := check[Receipt](t, s, mutations, body); got != receipts[i] {
			t.Fatal("bad replay")
		}
	}
	expectFailure(t, s, mutations, mutation("0", 0, Operation{Kind: "mkdir", Path: "/other"}), reused)
	if s.catalogSize >= 1024 || len(s.ledger.packed) < 3 {
		t.Fatal("not incremental")
	}
}
func TestLedgerFaults(t *testing.T) {
	for _, stage := range []string{"log-write", "log-sync", "catalog-sync", "catalog-rename", "catalog-directory"} {
		t.Run(stage, func(t *testing.T) {
			s := journalFixture(t)
			first := mutation("one", 0, Operation{Kind: "create", Path: "/f", Data: []byte("old")})
			check[Receipt](t, s, mutations, first)
			body := mutation("two", 1, Operation{Kind: "replace", Path: "/f", Data: []byte("new")})
			s.fault = func(label string) error {
				if label == stage {
					return syscall.EIO
				}
				return nil
			}
			expectFailure(t, s, mutations, body, uncertain)
			if !s.frozen || s.Status().Revision != 1 {
				t.Fatal("not fenced")
			}
			s = reopen(t, s)
			if stage == "catalog-directory" {
				if s.Status().Revision != 2 {
					t.Fatal("missing published receipt")
				}
				exact(t, s, "/f", []byte("new"))
			} else {
				if s.Status().Revision != 1 {
					t.Fatal("unpublished receipt")
				}
				exact(t, s, "/f", []byte("old"))
				expectFailure(t, s, mutations+"/two", nil, missing)
			}
			check[Receipt](t, s, mutations, body)
			s = reopen(t, s)
			exact(t, s, "/f", []byte("new"))
			if err := s.VerifyStable(context.Background(), 2); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestLedgerDamage(t *testing.T) {
	for _, name := range []string{"suffix", "digest", "short", "symlink", "head"} {
		t.Run(name, func(t *testing.T) {
			s := journalFixture(t)
			check[Receipt](t, s, mutations, mutation("a", 0, Operation{Kind: "create", Path: "/f", Data: []byte("keep")}))
			file := filepath.Join(s.root, s.ledger.head.File)
			if name == "head" {
				file = filepath.Join(s.root, "catalog")
			}
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "suffix":
				f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.Write(raw[:12]); err != nil {
					t.Fatal(err)
				}
				f.Close()
				s = reopen(t, s)
				check[Receipt](t, s, mutations, mutation("b", 1, Operation{Kind: "mkdir", Path: "/d"}))
				s = reopen(t, s)
				exact(t, s, "/f", []byte("keep"))
				if data, err := os.ReadFile(file); err != nil || !bytes.Equal(data, append(raw, raw[:12]...)) {
					t.Fatal("lost evidence")
				}
				return
			case "symlink":
				if err = os.Rename(file, file+".prior"); err != nil {
					t.Fatal(err)
				}
				if err = os.Symlink(file+".prior", file); err != nil {
					t.Fatal(err)
				}
			default:
				if name == "short" {
					raw = raw[:len(raw)-1]
				} else {
					raw[len(raw)/2] ^= 1
				}
				if err = os.WriteFile(file, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.VerifyStable(context.Background(), 1); err == nil {
				t.Fatal("accepted damaged store")
			}
			s.Close()
			if bad, err := OpenExisting(s.root, fixtureQuota); err == nil {
				bad.Close()
				t.Fatal("accepted damage on reopen")
			}
		})
	}
}
func TestLedgerQuota(t *testing.T) {
	s, err := CreateJournal(filepath.Join(t.TempDir(), "store"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.mutate(context.Background(), Mutation{ID: "large", Ops: []Operation{{Kind: "create", Path: "/f", Data: make([]byte, 4096)}}}, digest(nil), false)
	if !errors.Is(err, full) || s.Status().Revision != 0 || s.ledger.head.Bytes != 0 {
		t.Fatal(err)
	}
}

func TestLedgerProcessExit(t *testing.T) {
	if root := os.Getenv("VOLUMI_LEDGER_CHILD"); root != "" {
		if !strings.HasPrefix(filepath.Base(filepath.Dir(filepath.Dir(root))), "TestLedgerProcessExit") || filepath.Base(root) != "store" {
			os.Exit(18)
		}
		s, err := OpenExisting(root, fixtureQuota)
		if err != nil {
			os.Exit(19)
		}
		stage := os.Getenv("VOLUMI_LEDGER_STAGE")
		s.fault = func(at string) error {
			if at == stage {
				os.Exit(77)
			}
			return nil
		}
		w := request(s, mutations, mutation("next", 1, Operation{Kind: "replace", Path: "/f", Data: []byte("next")}))
		if w.Code == 200 && stage == "ack" {
			os.Exit(77)
		}
		os.Exit(20)
	}
	for _, stage := range []string{"log-sync", "catalog-sync", "catalog-rename", "catalog-directory", "ack"} {
		s := journalFixture(t)
		check[Receipt](t, s, mutations, mutation("first", 0, Operation{Kind: "create", Path: "/f", Data: []byte("before")}))
		s.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLedgerProcessExit$")
		cmd.Env = append(os.Environ(), "VOLUMI_LEDGER_CHILD="+s.root, "VOLUMI_LEDGER_STAGE="+stage)
		err := cmd.Run()
		cancel()
		if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 77 {
			t.Fatal(stage, err, s.root)
		}
		s = reopen(t, s)
		if stage == "ack" || stage == "catalog-directory" {
			exact(t, s, "/f", []byte("next"))
			if s.Status().Revision != 2 {
				t.Fatal(stage)
			}
		} else {
			exact(t, s, "/f", []byte("before"))
			if s.Status().Revision != 1 {
				t.Fatal(stage)
			}
		}
		check[Receipt](t, s, mutations, mutation("next", 1, Operation{Kind: "replace", Path: "/f", Data: []byte("next")}))
		s = reopen(t, s)
		if s.Status().Revision != 2 {
			t.Fatal("double publish")
		}
		exact(t, s, "/f", []byte("next"))
	}
}
func TestLedgerConcurrentReplay(t *testing.T) {
	s := journalFixture(t)
	body := mutation("same", 0, Operation{Kind: "create", Path: "/f", Data: []byte("abc")})
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if w := request(s, mutations, body); w.Code != 200 {
				t.Error(w.Code)
			}
		}()
	}
	wg.Wait()
	s = reopen(t, s)
	if s.Status().Revision != 1 {
		t.Fatal("duplicate publication")
	}
	exact(t, s, "/f", []byte("abc"))
}

func TestLedgerDamagedBeforePublish(t *testing.T) {
	for _, target := range []string{"lock", "external", "checkpoint", "log"} {
		t.Run(target, func(t *testing.T) {
			s := journalFixture(t)
			data := append(bytes.Repeat([]byte("x"), blockSize), bytes.Repeat([]byte("y"), blockSize)...)
			data = append(data, bytes.Repeat([]byte("z"), blockSize)...)
			check[Receipt](t, s, mutations, mutation("one", 0, Operation{Kind: "create", Path: "/f", Data: data}))
			key := s.ledger.head.File
			switch target {
			case "checkpoint":
				key = s.ledger.head.Checkpoint
			case "external":
				found := false
				for _, k := range s.state.Live.Blocks[s.state.Live.Paths["/f"]] {
					if _, ok := s.ledger.packed[k]; !ok {
						key = k
						found = true
						break
					}
				}
				if !found {
					t.Fatal("external block absent")
				}
			case "lock":
				key = "owner.lock"
				if err := os.Rename(filepath.Join(s.root, key), filepath.Join(s.root, "prior")); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(s.root, key), nil, 0600); err != nil {
				t.Fatal(err)
			}
			expectFailure(t, s, mutations, mutation("mode", 1, Operation{Kind: "chmod", Mode: 0400, Path: "/f"}), "EIO")
			if s.Status().Revision != 1 {
				t.Fatal("accepted damage")
			}
		})
	}
}

// Blocks that share a record need it checked once per request and not once
// each. The next request checks the disk again.
func TestLedgerSharedRecord(t *testing.T) {
	s := journalFixture(t)
	body := []byte("inline")
	key := digest(body)
	check[Receipt](t, s, mutations, mutation("0", 0, Operation{Kind: "create", Path: "/f", Data: body}))
	exact(t, s, "/f", body)
	first, err := s.blob(key)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := s.blob(key); err != nil || &again[0] != &first[0] {
		t.Fatal("checked twice ", err)
	}
	f, err := os.OpenFile(filepath.Join(s.root, s.ledger.head.File), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	one := make([]byte, 1)
	f.ReadAt(one, 100)
	f.WriteAt([]byte{one[0] ^ 1}, 100)
	url := fmt.Sprintf("/v1/read?path=/f&inode=%d&version=1&length=6&offset=0", s.state.Live.Paths["/f"])
	if _, err := s.dispatch(httptest.NewRequest("GET", url, nil), nil); !errors.Is(err, corrupt) {
		t.Fatal("damage was not found: ", err)
	}
}
