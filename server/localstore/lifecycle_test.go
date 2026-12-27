package localstore

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func assertLifecycle(t *testing.T, s *Store, revision, floor uint64, receipts int, blobs ...string) {
	t.Helper()
	state, err := load(filepath.Join(s.root, stateName))
	if err != nil {
		t.Fatal(err)
	}
	gotRevision, err := s.Revision()
	if err != nil || gotRevision != revision {
		t.Fatalf("live revision = %d, %v, want %d", gotRevision, err, revision)
	}
	gotFloor, err := s.RetryFloor()
	if err != nil || gotFloor != floor {
		t.Fatalf("live floor = %d, %v, want %d", gotFloor, err, floor)
	}
	if state.Revision != revision || state.RetryFloor != floor ||
		len(state.Receipts) != receipts || len(state.Blobs) != len(blobs) {
		t.Fatalf("unexpected persisted state: %+v", state)
	}
	for _, blob := range blobs {
		if data, ok := state.Blobs[digest([]byte(blob))]; !ok || !bytes.Equal(data, []byte(blob)) {
			t.Fatalf("persisted blob = %q, %t, want %q", data, ok, blob)
		}
	}
}

func reopen(t *testing.T, s *Store, root string) *Store {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = next.Close() })
	return next
}

func TestCheckpointReclaimsHistoryAndPreservesSharedLiveContent(t *testing.T) {
	s, root := fixture(t, 6)
	seed := Mutation{"seed", 0, []Operation{
		fileOp(Create, "shared", "old"), fileOp(Create, "work", "old"),
		{Kind: Link, Name: "link", To: "work"},
	}}
	r := apply(t, s, seed)
	apply(t, s, Mutation{"replace", 1, []Operation{fileOp(Replace, "work", "new")}})
	apply(t, s, Mutation{"delete", 2, []Operation{{Kind: Delete, Name: "shared"}}})
	blocked := Mutation{"quota", 3, []Operation{fileOp(Create, "shared", "new"), fileOp(Create, "extra", "end")}}
	_, err := s.Apply(blocked)
	expectError(t, err, ErrQuota)
	expectError(t, s.Checkpoint(2), ErrStale)
	assertLifecycle(t, s, 3, 0, 3, "old", "new")
	if apply(t, s, seed) != r {
		t.Fatal("quota failure changed the original receipt")
	}
	if err := s.Checkpoint(3); err != nil {
		t.Fatal(err)
	}
	s = reopen(t, s, root)
	assertLifecycle(t, s, 3, 3, 0, "new")
	assertRead(t, s, "work", 3, "new")
	if got, err := s.Lookup("link", 3); err != nil || got != (Entry{Target: "work"}) {
		t.Fatalf("checkpoint changed link: %v, %v", got, err)
	}
	_, err = s.Lookup("shared", 3)
	expectError(t, err, ErrMissing)
	for _, id := range []string{"seed", "quota", "never-issued"} {
		_, err := s.Receipt(id)
		expectError(t, err, ErrExpired)
		_, err = s.Apply(Mutation{id, 3, blocked.Ops})
		expectError(t, err, ErrExpired)
	}
	for _, id := range []string{"03/quota", "4/quota", "0/quota", "3/a/b", "3/.."} {
		_, err := s.Receipt(id)
		expectError(t, err, ErrInvalid)
	}
	_, err = s.Receipt("3/quota")
	expectError(t, err, ErrMissing)
	_, err = s.Apply(Mutation{"3/stale", 2, blocked.Ops})
	expectError(t, err, ErrStale)
	batch := Mutation{"3/quota", 3, blocked.Ops}
	retained := apply(t, s, batch)
	changed := Mutation{batch.ID, batch.Expected, []Operation{fileOp(Create, "other", "end")}}
	_, err = s.Apply(changed)
	expectError(t, err, ErrReuse)
	assertLifecycle(t, s, 4, 3, 1, "new", "end")
	expectError(t, s.Checkpoint(3), ErrStale)
	apply(t, s, Mutation{"3/delete", 4, []Operation{{Kind: Delete, Name: "work"}, {Kind: Delete, Name: "extra"}}})
	if err := s.Checkpoint(5); err != nil {
		t.Fatal(err)
	}
	assertLifecycle(t, s, 5, 5, 0, "new")
	assertRead(t, s, "shared", 5, "new")
	if retained.Revision != 4 {
		t.Fatal("incorrect batch receipt", retained)
	}
	batch.Expected = 5
	_, err = s.Apply(batch)
	expectError(t, err, ErrExpired)
}

func TestCheckpointRetainsFullLiveQuota(t *testing.T) {
	s, root := fixture(t, 3)
	apply(t, s, Mutation{"seed", 0, []Operation{fileOp(Create, "file", "old")}})
	if err := s.Checkpoint(1); err != nil {
		t.Fatal(err)
	}
	s = reopen(t, s, root)
	_, err := s.Apply(Mutation{"1/update", 1, []Operation{fileOp(Replace, "file", "x")}})
	expectError(t, err, ErrQuota)
	_, err = s.Receipt("1/update")
	expectError(t, err, ErrMissing)
	assertRead(t, s, "file", 1, "old")
	assertLifecycle(t, s, 1, 1, 0, "old")
}

func TestReceiptExhaustionAndRepeatedCheckpoints(t *testing.T) {
	s, root := fixture(t, 2)
	var revision uint64
	var retired Mutation
	for cycle := 0; cycle < 3; cycle++ {
		floor := revision
		var latest Mutation
		var receipt Receipt
		for i := 0; i < maxReceipts; i++ {
			id := fmt.Sprintf("change-%d", i)
			if floor != 0 {
				id = fmt.Sprintf("%d/%s", floor, id)
			}
			var op Operation
			switch i % 4 {
			case 0:
				op = fileOp(Create, "file", "a")
			case 1:
				op = fileOp(Replace, "file", "b")
			case 2:
				op = Operation{Kind: Delete, Name: "file"}
			case 3:
				op = Operation{Kind: Link, Name: "link", To: "file"}
			}
			ops := []Operation{op}
			if op.Kind == Link {
				ops = append(ops, Operation{Kind: Delete, Name: "link"})
			}
			latest = Mutation{id, revision, ops}
			receipt = apply(t, s, latest)
			revision++
			if receipt.Revision != revision || apply(t, s, latest) != receipt {
				t.Fatalf("wrong revision or replay at %d", revision)
			}
		}
		id := "overflow"
		if floor != 0 {
			id = fmt.Sprintf("%d/%s", floor, id)
		}
		_, err := s.Apply(Mutation{id, revision, []Operation{fileOp(Create, "file", "a")}})
		expectError(t, err, ErrQuota)
		assertLifecycle(t, s, revision, floor, maxReceipts, "a", "b")
		s = reopen(t, s, root)
		if got, err := s.Receipt(latest.ID); got != receipt || err != nil || apply(t, s, latest) != receipt {
			t.Fatalf("receipt at capacity = %v, %v", got, err)
		}
		if err := s.Checkpoint(revision); err != nil {
			t.Fatal(err)
		}
		s = reopen(t, s, root)
		assertLifecycle(t, s, revision, revision, 0)
		_, err = s.Lookup("file", revision)
		expectError(t, err, ErrMissing)
		if cycle == 0 {
			retired = latest
		}
		for _, m := range []Mutation{latest, retired} {
			_, err := s.Apply(m)
			expectError(t, err, ErrExpired)
			_, err = s.Receipt(m.ID)
			expectError(t, err, ErrExpired)
		}
		if err := s.Checkpoint(revision); err != nil {
			t.Fatalf("idempotent checkpoint: %v", err)
		}
	}
}

func TestCheckpointConcurrentWithMutation(t *testing.T) {
	for trial := 0; trial < 12; trial++ {
		s, _ := fixture(t, 4)
		seed := Mutation{"seed", 0, []Operation{fileOp(Create, "original", "a")}}
		receipt := apply(t, s, seed)
		m := Mutation{"new", 1, []Operation{fileOp(Create, "other", "b")}}
		start := make(chan struct{})
		var group sync.WaitGroup
		var writeErr, checkpointErr error
		group.Add(2)
		go func() {
			defer group.Done()
			<-start
			_, writeErr = s.Apply(m)
		}()
		go func() {
			defer group.Done()
			<-start
			checkpointErr = s.Checkpoint(1)
		}()
		close(start)
		group.Wait()
		if checkpointErr == nil {
			expectError(t, writeErr, ErrExpired)
			assertLifecycle(t, s, 1, 1, 0, "a")
			_, err := s.Lookup("other", 1)
			expectError(t, err, ErrMissing)
		} else {
			expectError(t, checkpointErr, ErrStale)
			if writeErr != nil || apply(t, s, seed) != receipt {
				t.Fatalf("mutation or replay failed: %v", writeErr)
			}
			assertLifecycle(t, s, 2, 0, 2, "a", "b")
			assertRead(t, s, "other", 2, "b")
		}
	}
}

func TestCheckpointFailuresAndRestart(t *testing.T) {
	s, root := fixture(t, 6)
	seed := Mutation{"seed", 0, []Operation{fileOp(Create, "file", "old")}}
	receipt := apply(t, s, seed)
	m := Mutation{"update", 1, []Operation{fileOp(Replace, "file", "new")}}
	s.testHook = func(point string) error {
		if point == "before-directory-sync" {
			return syscall.EIO
		}
		return nil
	}
	_, err := s.Apply(m)
	expectError(t, err, ErrUncertain)
	expectError(t, s.Checkpoint(2), ErrUncertain)
	s = reopen(t, s, root)
	if got := apply(t, s, m); got.Revision != 2 {
		t.Fatal("unresolved mutation receipt", got)
	}

	for _, point := range []string{"before-file-sync", "before-rename"} {
		s.testHook = func(stage string) error {
			if stage == point {
				return syscall.ENOSPC
			}
			return nil
		}
		expectError(t, s.Checkpoint(2), syscall.ENOSPC)
		assertLifecycle(t, s, 2, 0, 2, "old", "new")
		if apply(t, s, seed) != receipt {
			t.Fatal("checkpoint failure changed old receipt")
		}
		s = reopen(t, s, root)
		assertLifecycle(t, s, 2, 0, 2, "old", "new")
	}
	s.testHook = func(point string) error {
		if point == "before-directory-sync" {
			return syscall.EIO
		}
		return nil
	}
	err = s.Checkpoint(2)
	expectError(t, err, ErrUncertain)
	expectError(t, err, syscall.EIO)
	_, err = s.Receipt(seed.ID)
	expectError(t, err, ErrUncertain)
	_, err = s.RetryFloor()
	expectError(t, err, ErrUncertain)
	s = reopen(t, s, root)
	assertLifecycle(t, s, 2, 2, 0, "new")
	assertRead(t, s, "file", 2, "new")
	_, err = s.Receipt(seed.ID)
	expectError(t, err, ErrExpired)
	if err := s.Checkpoint(2); err != nil {
		t.Fatalf("replaying the same checkpoint: %v", err)
	}
}

func TestCheckpointAmbiguousRenameReply(t *testing.T) {
	s, root := fixture(t, 6)
	apply(t, s, Mutation{"seed", 0, []Operation{fileOp(Create, "file", "old")}})
	apply(t, s, Mutation{"change", 1, []Operation{fileOp(Replace, "file", "new")}})
	s.testHook = func(point string) error {
		if point == "rename-reply" {
			return syscall.EIO
		}
		return nil
	}
	err := s.Checkpoint(2)
	expectError(t, err, ErrUncertain)
	expectError(t, err, syscall.EIO)
	_, err = s.Read("file", 2, 0, 3)
	expectError(t, err, ErrUncertain)
	s = reopen(t, s, root)
	assertRead(t, s, "file", 2, "new")
	assertLifecycle(t, s, 2, 2, 0, "new")
	_, err = s.Receipt("seed")
	expectError(t, err, ErrExpired)
}

func TestInvalidLifecycleSnapshotFailsClosed(t *testing.T) {
	for _, edit := range [][2]string{
		{`"Version":2`, `"Version":1`},
		{`"RetryFloor":1`, `"RetryFloor":3`},
		{`"1/update"`, `"0/update"`},
		{`"Revision":2,"Digest"`, `"Revision":1,"Digest"`},
	} {
		t.Run(edit[1], func(t *testing.T) {
			s, root := fixture(t, 4)
			apply(t, s, Mutation{"seed", 0, []Operation{fileOp(Create, "file", "old")}})
			if err := s.Checkpoint(1); err != nil {
				t.Fatal(err)
			}
			apply(t, s, Mutation{"1/update", 1, []Operation{fileOp(Replace, "file", "x")}})
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, stateName)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), edit[0]) {
				t.Fatalf("mutation pattern absent from fixture: %s", edit[0])
			}
			if err := os.WriteFile(path, []byte(strings.Replace(string(raw), edit[0], edit[1], 1)), 0600); err != nil {
				t.Fatal(err)
			}
			_, err = Open(root)
			expectError(t, err, ErrIntegrity)
		})
	}
}
