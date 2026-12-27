package writequeue

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"volumi.local/server/drive"
)

func note(rev uint64) drive.Mutation {
	return drive.Mutation{ID: fmt.Sprintf("n%d", rev), ExpectedRevision: rev, Ops: []drive.Operation{{Kind: "mkdir", Path: fmt.Sprintf("/d%d", rev)}}}
}

// Interrupt every persistence step of stage, mark and release. A reopened
// queue must show a state that existed, never lose a committed frame or a
// mark that a sender may have relied on, and never free a frame early.
func TestBatchCrashPoints(t *testing.T) {
	stop := errors.New("killed")
	for kill := 1; ; kill++ {
		root, err := filepath.EvalSymlinks(t.TempDir())
		must(t, err)
		dir := filepath.Join(root, "q")
		q, err := Open(dir, "w", 1<<20)
		must(t, err)
		steps := 0
		q.fault = func(string) error {
			if steps++; steps >= kill {
				return stop
			}
			return nil
		}
		committed, marked, acked, done := 0, false, false, false
		func() {
			for i := 0; i < 5; i++ {
				if q.Stage(note(uint64(i))) != nil {
					return
				}
			}
			if q.Commit() != nil {
				return
			}
			committed = 5
			if q.Stage(note(5)) != nil {
				return
			}
			if q.Mark(Batch{4, "b1", strings.Repeat("ab", 32)}) != nil {
				return
			}
			committed, marked = 6, true
			if q.AckBatch("b1") != nil {
				return
			}
			if q.Commit() != nil { // nothing new, so this persists the release
				return
			}
			acked, done = true, true
		}()
		q.Close()
		q, err = Open(dir, "w", 1<<20)
		must(t, err)
		frames, next, err := q.Pending(10)
		must(t, err)
		remote, batch := q.Remote()
		switch {
		case int(next) < committed:
			t.Fatal(kill, "lost a committed frame", next)
		case marked && batch == nil && remote == 0:
			t.Fatal(kill, "lost the mark")
		case batch != nil && (batch.Count != 4 || remote != 0 || len(frames) != 6):
			t.Fatal(kill, batch, remote, len(frames))
		case remote == 1 && (len(frames) != 2 || frames[0].ExpectedRevision != 4 || !marked):
			t.Fatal(kill, "wrong release", len(frames))
		case acked && remote != 1:
			t.Fatal(kill, "release not durable")
		}
		must(t, q.Close())
		if done {
			if kill < 10 {
				t.Fatal("steps not exercised")
			}
			return
		}
	}
}

func TestBatchRules(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	q, err := Open(filepath.Join(root, "q"), "w", 1<<20)
	must(t, err)
	defer q.Close()
	sum := strings.Repeat("ab", 32)
	for i := uint64(0); i < 3; i++ {
		must(t, q.Append(note(i)))
	}
	if q.Mark(Batch{4, "b", sum}) == nil || q.Mark(Batch{0, "b", sum}) == nil || q.Mark(Batch{1, "b", "zz"}) == nil || q.AckBatch("b") == nil {
		t.Fatal("invalid mark")
	}
	must(t, q.Mark(Batch{2, "b", sum}))
	if q.Mark(Batch{1, "c", sum}) == nil || q.AckBatch("c") == nil || q.Ack("n0") == nil {
		t.Fatal("second outstanding batch")
	}
	must(t, q.AckBatch("b"))
	if frames, err := q.Peek(9, 1<<20); err != nil || len(frames) != 1 || frames[0].ID != "n2" {
		t.Fatal(frames, err)
	}
	if remote, batch := q.Remote(); remote != 1 || batch != nil {
		t.Fatal(remote, batch)
	}
}

// Space released in memory still belongs to the durable cursor. Filling the
// ring right after a release must not overwrite what a crash would replay.
func TestBatchReleasedSpace(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	dir := filepath.Join(root, "q")
	q, err := Open(dir, "w", 4096)
	must(t, err)
	rev := uint64(0)
	fill := func() {
		for q.Stage(note(rev)) == nil {
			rev++
		}
	}
	fill()
	must(t, q.Commit())
	must(t, q.Mark(Batch{2, "b", strings.Repeat("ab", 32)}))
	must(t, q.AckBatch("b"))
	fill() // not committed, as in a crash
	must(t, q.Close())
	q, err = Open(dir, "w", 4096)
	must(t, err)
	if _, batch := q.Remote(); batch == nil || q.records[0].id != "n0" {
		t.Fatal("the marked batch must still be replayable")
	}
	must(t, q.AckBatch("b"))
	must(t, q.Commit())
	before := rev
	rev = q.tail.Next
	fill()
	if rev <= q.records[0].rev+1 || before == 0 {
		t.Fatal("durably released space was not reused")
	}
	must(t, q.Close())
}
