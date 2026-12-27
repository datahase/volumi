package localstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

func fixture(t *testing.T, quota int) (*Store, string) {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "synthetic-store")
	store, err := CreateFixture(root, quota)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, root
}

func fileOp(kind Kind, name, text string) Operation {
	return Operation{Kind: kind, Name: name, Data: []byte(text), Hash: digest([]byte(text))}
}

func expectError(t *testing.T, got, expected error) {
	t.Helper()
	if !errors.Is(got, expected) {
		t.Fatalf("error = %v, want %v", got, expected)
	}
}

func apply(t *testing.T, s *Store, m Mutation) Receipt {
	t.Helper()
	r, err := s.Apply(m)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func assertRead(t *testing.T, s *Store, name string, revision uint64, value string) {
	t.Helper()
	data, err := s.Read(name, revision, 0, len(value))
	if err != nil || string(data) != value {
		t.Fatalf("read %s at %d: %q, %v", name, revision, data, err)
	}
	if _, err := s.Read(name, revision, len(value), 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("read after EOF: %v", err)
	}
}

func TestRevisionReplayAndAtomicFailure(t *testing.T) {
	s, root := fixture(t, 64)
	m := Mutation{"create", 0, []Operation{fileOp(Create, "sample", "abc")}}
	r := apply(t, s, m)
	if r.Revision != 1 || apply(t, s, m) != r {
		t.Fatal("replay changed receipt or revision")
	}
	m.Ops[0] = fileOp(Create, "sample", "different")
	_, err := s.Apply(m)
	expectError(t, err, ErrReuse)
	_, err = s.Apply(Mutation{"stale", 0, []Operation{fileOp(Create, "other", "x")}})
	expectError(t, err, ErrStale)
	_, err = s.Apply(Mutation{"partial", 1, []Operation{
		fileOp(Create, "other", "x"), {Kind: Delete, Name: "missing"},
	}})
	expectError(t, err, ErrMissing)
	_, err = s.Lookup("other", 1)
	expectError(t, err, ErrMissing)
	_, err = s.Receipt("partial")
	expectError(t, err, ErrMissing)
	part, err := s.Read("sample", 1, 1, 2)
	if err != nil || string(part) != "bc" {
		t.Fatalf("range = %q, %v", part, err)
	}
	part[0] = 'z'
	assertRead(t, s, "sample", 1, "abc")
	m.Ops[0] = fileOp(Create, "sample", "abc")
	apply(t, s, Mutation{"move", 1, []Operation{{Kind: Rename, Name: "sample", To: "moved"}}})
	_, err = s.Lookup("sample", 2)
	expectError(t, err, ErrMissing)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	restored, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	assertRead(t, restored, "moved", 2, "abc")
	if apply(t, restored, m) != r {
		t.Fatal("historical receipt did not survive restart")
	}
}

func TestQuotaAndConfinement(t *testing.T) {
	s, root := fixture(t, 4)
	apply(t, s, Mutation{"first", 0, []Operation{fileOp(Create, "a", "abcd")}})
	apply(t, s, Mutation{"duplicate-content", 1, []Operation{fileOp(Create, "b", "abcd")}})
	apply(t, s, Mutation{"unlink", 2, []Operation{{Kind: Delete, Name: "a"}}})
	_, err := s.Apply(Mutation{"quota", 3, []Operation{fileOp(Replace, "b", "e")}})
	expectError(t, err, ErrQuota)
	assertRead(t, s, "b", 3, "abcd")
	for _, name := range []string{"", ".", "..", "../other", "/absolute", "a\\b", "a\x00b"} {
		_, err := s.Apply(Mutation{"bad", 3, []Operation{fileOp(Create, name, "abcd")}})
		expectError(t, err, ErrInvalid)
	}
	_, err = s.Apply(Mutation{"link-out", 3, []Operation{{Kind: Link, Name: "link", To: "../other"}}})
	expectError(t, err, ErrInvalid)
	apply(t, s, Mutation{"link", 3, []Operation{{Kind: Link, Name: "link", To: "b"}}})
	entry, err := s.Lookup("link", 4)
	if err != nil || entry.Target != "b" {
		t.Fatalf("link = %+v, %v", entry, err)
	}
	_, err = s.Read("link", 4, 0, 1)
	expectError(t, err, ErrInvalid)
	_, err = s.Apply(Mutation{"hash", 4, []Operation{{Kind: Create, Name: "bad-hash", Data: []byte("bad"), Hash: digest([]byte("abcd"))}}})
	expectError(t, err, ErrIntegrity)
	_, err = s.Apply(Mutation{"large", 4, []Operation{{Kind: Create, Name: "large", Data: make([]byte, maxFile+1), Hash: digest(nil)}}})
	expectError(t, err, ErrInvalid)
	_, err = Open(root)
	expectError(t, err, ErrBusy)

	parent := filepath.Dir(root)
	target := filepath.Join(parent, "outside-marker")
	if err := os.WriteFile(target, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "root-link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	_, err = Open(link)
	expectError(t, err, ErrIntegrity)
	_, err = CreateFixture(filepath.Join(link, "child"), 4)
	expectError(t, err, ErrInvalid)
	s.Close()
	if err := os.Symlink(target, filepath.Join(root, pendingName)); err != nil {
		t.Fatal(err)
	}
	_, err = Open(root)
	expectError(t, err, ErrIntegrity)
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "outside" {
		t.Fatal("fixture touched outside target")
	}
	if err := os.Remove(filepath.Join(root, pendingName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, stateName), filepath.Join(root, "for-study")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, filepath.Join(root, stateName)); err != nil {
		t.Fatal(err)
	}
	_, err = Open(root)
	expectError(t, err, ErrIntegrity)
}

func TestConcurrentWritersAndReplay(t *testing.T) {
	s, _ := fixture(t, 64)
	start := make(chan struct{})
	outcomes := make(chan error, 16)
	var group sync.WaitGroup
	for i := 0; i < cap(outcomes); i++ {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			<-start
			name := fmt.Sprintf("file-%d", i)
			_, err := s.Apply(Mutation{name, 0, []Operation{fileOp(Create, name, "x")}})
			outcomes <- err
		}(i)
	}
	close(start)
	group.Wait()
	close(outcomes)
	successes := 0
	for err := range outcomes {
		if err == nil {
			successes++
		} else {
			expectError(t, err, ErrStale)
		}
	}
	if successes != 1 {
		t.Fatalf("successes = %d", successes)
	}
	m := Mutation{"same", 1, []Operation{fileOp(Create, "same", "y")}}
	outcomes = make(chan error, 8)
	for i := 0; i < cap(outcomes); i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			r, err := s.Apply(m)
			if err == nil && r.Revision != 2 {
				err = fmt.Errorf("unexpected receipt %v", r)
			}
			outcomes <- err
		}()
	}
	group.Wait()
	close(outcomes)
	for err := range outcomes {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestInjectedErrorsAndRestart(t *testing.T) {
	s, root := fixture(t, 64)
	apply(t, s, Mutation{"seed", 0, []Operation{fileOp(Create, "file", "old")}})
	m := Mutation{"update", 1, []Operation{fileOp(Replace, "file", "new")}}
	s.testHook = func(stage string) error {
		if stage == "before-file-sync" {
			return syscall.ENOSPC
		}
		return nil
	}
	_, err := s.Apply(m)
	expectError(t, err, syscall.ENOSPC)
	assertRead(t, s, "file", 1, "old")
	_, err = s.Receipt("update")
	expectError(t, err, ErrMissing)
	if _, err := os.Lstat(filepath.Join(root, pendingName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging remains after rejected operation: %v", err)
	}
	s.testHook = func(stage string) error {
		if stage == "before-directory-sync" {
			return syscall.EIO
		}
		return nil
	}
	_, err = s.Apply(m)
	expectError(t, err, ErrUncertain)
	expectError(t, err, syscall.EIO)
	_, err = s.Apply(m)
	expectError(t, err, ErrUncertain)
	_, err = s.Read("file", 1, 0, 3)
	expectError(t, err, ErrUncertain)
	s.Close()
	restored, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	// The OS stayed running after rename. This is not a power-loss oracle.
	assertRead(t, restored, "file", 2, "new")
	if r := apply(t, restored, m); r.Revision != 2 {
		t.Fatalf("receipt after uncertain commit = %v", r)
	}
}

func TestProcessCrashRecovery(t *testing.T) {
	for _, action := range []string{"apply", "checkpoint"} {
		t.Run(action, func(t *testing.T) { testProcessCrashRecovery(t, action) })
	}
}

func testProcessCrashRecovery(t *testing.T, action string) {
	for _, point := range []string{"before-file-sync", "before-rename", "before-directory-sync", "acknowledged"} {
		t.Run(point, func(t *testing.T) {
			s, root := fixture(t, 64)
			seed := Mutation{"seed", 0, []Operation{fileOp(Create, "file", "old")}}
			apply(t, s, seed)
			if action == "checkpoint" {
				apply(t, s, Mutation{"update", 1, []Operation{fileOp(Replace, "file", "kept")}})
			}
			s.Close()
			marker := filepath.Join(filepath.Dir(root), "child-ready")
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCrashChild$")
			cmd.Env = append(os.Environ(), "VOLUMI_TEST_ROOT="+root, "VOLUMI_TEST_POINT="+point,
				"VOLUMI_TEST_ACTION="+action)
			var childLog bytes.Buffer
			cmd.Stdout, cmd.Stderr = &childLog, &childLog
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waited := false
			defer func() {
				if !waited {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			for {
				if _, err := os.Stat(marker); err == nil {
					break
				}
				select {
				case <-ctx.Done():
					_ = cmd.Wait()
					waited = true
					t.Fatalf("child did not reach %s: %s", point, childLog.String())
				case <-time.After(10 * time.Millisecond):
				}
			}
			_, err := Open(root)
			expectError(t, err, ErrBusy)
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			err = cmd.Wait()
			waited = true
			exit, ok := err.(*exec.ExitError)
			if !ok || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("expected SIGKILL, got %v (%s)", err, childLog.String())
			}
			r, err := Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			beforeRename := point == "before-file-sync" || point == "before-rename"
			if action == "checkpoint" {
				assertRead(t, r, "file", 2, "kept")
				if beforeRename {
					assertLifecycle(t, r, 2, 0, 2, "old", "kept")
					if got, err := r.Receipt(seed.ID); err != nil || got != apply(t, r, seed) {
						t.Fatalf("pre-checkpoint receipt = %v, %v", got, err)
					}
				} else {
					assertLifecycle(t, r, 2, 2, 0, "kept")
					_, err := r.Receipt(seed.ID)
					expectError(t, err, ErrExpired)
					_, err = r.Apply(seed)
					expectError(t, err, ErrExpired)
				}
			} else if beforeRename {
				assertRead(t, r, "file", 1, "old")
				_, err := r.Receipt("child")
				expectError(t, err, ErrMissing)
			} else {
				assertRead(t, r, "file", 2, "new")
				if receipt, err := r.Receipt("child"); err != nil || receipt.Revision != 2 {
					t.Fatalf("recovered receipt %v, %v", receipt, err)
				}
			}
			if _, err := os.Lstat(filepath.Join(root, pendingName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("abandoned staging not recovered: %v", err)
			}
		})
	}
}

func TestCrashChild(t *testing.T) {
	root := os.Getenv("VOLUMI_TEST_ROOT")
	if root == "" {
		return
	}
	point := os.Getenv("VOLUMI_TEST_POINT")
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	wait := func() {
		err := os.WriteFile(filepath.Join(filepath.Dir(root), "child-ready"), nil, 0600)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Second)
	}
	s.testHook = func(stage string) error {
		if stage == point {
			wait()
		}
		return nil
	}
	if os.Getenv("VOLUMI_TEST_ACTION") == "checkpoint" {
		if err := s.Checkpoint(2); err != nil {
			t.Fatal(err)
		}
	} else {
		apply(t, s, Mutation{"child", 1, []Operation{fileOp(Replace, "file", "new")}})
	}
	if point == "acknowledged" {
		wait()
	}
	t.Fatal("parent did not kill the child")
}

func TestCorruptAndOversizedStoreFailClosed(t *testing.T) {
	for _, corruption := range []string{"hash", "trailing-json", "oversized"} {
		t.Run(corruption, func(t *testing.T) {
			s, root := fixture(t, 64)
			apply(t, s, Mutation{"seed", 0, []Operation{fileOp(Create, "file", "old")}})
			s.Close()
			path := filepath.Join(root, stateName)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			switch corruption {
			case "hash":
				raw = bytes.Replace(raw, []byte("b2xk"), []byte("bmV3"), 1)
			case "trailing-json":
				raw = append(raw, []byte("{}")...)
			case "oversized":
				raw = make([]byte, maxState+1)
			}
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			_, err = Open(root)
			expectError(t, err, ErrIntegrity)
		})
	}
}
