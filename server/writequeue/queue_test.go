package writequeue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
	"volumi.local/server/drive"
)

const workspace = "test_ws"
const budget = 4096

func pending(i uint64) drive.Mutation {
	mode := uint32(0600)
	ns := int64(0)
	return drive.Mutation{ID: fmt.Sprintf("q%03d", i), ExpectedRevision: i, Ops: []drive.Operation{
		{Kind: "write", Path: "/a", Offset: 9, Data: []byte{0, byte(i), 255, 0}},
		{Kind: "setattr", Path: "/a", SetMtime: &ns, SetMode: &mode},
	}}
}
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func tmp(t *testing.T) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	return filepath.Join(p, "queue")
}
func open(t *testing.T, path string, limit int64) *Queue {
	t.Helper()
	q, err := Open(path, workspace, limit)
	must(t, err)
	t.Cleanup(func() { must(t, q.Close()) })
	return q
}
func head(t *testing.T, q *Queue, want drive.Mutation) {
	t.Helper()
	got, ok, err := q.Head()
	must(t, err)
	a, e := json.Marshal(got)
	must(t, e)
	b, e := json.Marshal(want)
	must(t, e)
	if !ok || !bytes.Equal(a, b) {
		t.Fatalf("head %s, want %s", a, b)
	}
}
func empty(t *testing.T, q *Queue) {
	t.Helper()
	_, ok, err := q.Head()
	if ok || err != nil || q.Bytes() != 0 {
		t.Fatal(ok, err, q.Bytes())
	}
}

func TestRingPinnedWrapAndRestart(t *testing.T) {
	a, b, c := pending(1), pending(2), pending(3)
	data, err := json.Marshal(a)
	must(t, err)
	size := int64(len(data) + frameHeader)
	for _, gap := range []int64{0, 1, frameHeader - 1, frameHeader + 1} {
		path := tmp(t)
		cap := 2*size + gap
		q := open(t, path, cap)
		must(t, q.Append(a))
		must(t, q.Append(b))
		must(t, q.Append(b))
		if q.Bytes() != 2*size || !errors.Is(q.Append(c), ErrFull) || !errors.Is(q.Ack(b.ID), ErrConflict) {
			t.Fatal(q.Bytes())
		}
		head(t, q, a)
		must(t, q.Ack(a.ID))
		must(t, q.Append(c))
		must(t, q.Close())
		q = open(t, path, cap)
		head(t, q, b)
		must(t, q.Ack(b.ID))
		head(t, q, c)
		must(t, q.Ack(c.ID))
		empty(t, q)
		if !errors.Is(q.Append(b), ErrConflict) {
			t.Fatal("old revision")
		}
		for i := uint64(10); i < 24; i++ {
			m := pending(i)
			must(t, q.Append(m))
			head(t, q, m)
			must(t, q.Ack(m.ID))
		}
		info, err := os.Stat(filepath.Join(path, "data"))
		must(t, err)
		if info.Size() > cap {
			t.Fatal(info.Size())
		}
		must(t, q.Close())
		q = open(t, path, cap)
		empty(t, q)
		if !errors.Is(q.Append(pending(23)), ErrConflict) {
			t.Fatal("forgot acknowledged revision")
		}
	}
}

func TestMutationIdentityAndOwnership(t *testing.T) {
	path := tmp(t)
	q := open(t, path, budget)
	if _, err := Open(path, workspace, budget); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	m := pending(21)
	must(t, q.Append(m))
	m.Ops[0].Data[0] = 2
	if !errors.Is(q.Append(m), ErrConflict) {
		t.Fatal("ID reuse")
	}
	m = pending(21)
	*m.Ops[1].SetMode = 0400
	if !errors.Is(q.Append(m), ErrConflict) {
		t.Fatal("changed attributes")
	}
	m = pending(21)
	m.ID = "changed"
	if !errors.Is(q.Append(m), ErrConflict) || !errors.Is(q.Append(pending(23)), ErrConflict) {
		t.Fatal("revision reused or skipped")
	}
	m = pending(22)
	m.Ops[0].Path = "/a\xff"
	if !errors.Is(q.Append(m), ErrConflict) {
		t.Fatal("lossy JSON")
	}
	first, _, err := q.Head()
	must(t, err)
	first.Ops[0].Data[1] = 99
	*first.Ops[1].SetMode = 0
	head(t, q, pending(21))
	must(t, q.Close())
	if !errors.Is(q.Append(pending(22)), os.ErrClosed) {
		t.Fatal("write after close")
	}
	for _, s := range []struct {
		ws  string
		max int64
	}{{"wrong", budget}, {workspace, budget + 1}} {
		if _, err = Open(path, s.ws, s.max); !errors.Is(err, ErrCorrupt) {
			t.Fatal(err)
		}
	}
	q = open(t, path, budget)
	head(t, q, pending(21))
}

func TestConcurrentAppend(t *testing.T) {
	path := tmp(t)
	q := open(t, path, budget)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := q.Append(pending(4)); err != nil {
				t.Error(err)
			}
			if _, ok, err := q.Head(); err != nil || !ok {
				t.Error(ok, err)
			}
		}()
	}
	wg.Wait()
	head(t, q, pending(4))
	must(t, q.Ack(pending(4).ID))
	empty(t, q)
}

func TestUnsafeOrCorrupt(t *testing.T) {
	for _, what := range []string{"state", "data", "directory", "symlink", "hardlink", "unknown", "foreign-mode", "stage-link"} {
		t.Run(what, func(t *testing.T) {
			p := tmp(t)
			q := open(t, p, budget)
			must(t, q.Append(pending(1)))
			must(t, q.Close())
			switch what {
			case "state", "data":
				f, err := os.OpenFile(filepath.Join(p, what), os.O_RDWR, 0)
				must(t, err)
				b := make([]byte, 1)
				_, err = f.ReadAt(b, 42)
				must(t, err)
				b[0] ^= 1
				_, err = f.WriteAt(b, 42)
				must(t, err)
				must(t, f.Close())
			case "symlink":
				alias := p + "-link"
				must(t, os.Symlink(p, alias))
				p = alias
			case "hardlink":
				must(t, os.Link(filepath.Join(p, "data"), p+"-link"))
			case "stage-link":
				must(t, os.Symlink(filepath.Join(p, "data"), filepath.Join(p, q.state.stage())))
			case "directory":
				must(t, os.Chmod(p, 0755))
			case "unknown":
				must(t, os.WriteFile(filepath.Join(p, "stray"), []byte("owner"), 0600))
			case "foreign-mode":
				must(t, os.Chmod(filepath.Join(p, "state"), 0644))
			}
			if q, err := Open(p, workspace, budget); err == nil {
				q.Close()
				t.Fatal("accepted corrupt or unsafe storage")
			}
		})
	}
}

func TestCrashChild(t *testing.T) {
	if os.Getenv("VOLUMI_QUEUE_CHILD") != "1" {
		t.Skip("subprocess helper")
	}
	p := os.Getenv("VOLUMI_QUEUE_FIXTURE")
	point := os.Getenv("VOLUMI_QUEUE_POINT")
	q, err := Open(p, workspace, budget)
	if point == "busy" && errors.Is(err, ErrBusy) {
		os.Exit(27)
	}
	must(t, err)
	q.fault = func(where string) error {
		if where == point {
			os.Exit(27)
		}
		return nil
	}
	if os.Getenv("VOLUMI_QUEUE_OP") == "append" {
		err = q.Append(pending(3))
	} else {
		err = q.Ack(pending(1).ID)
	}
	t.Fatal("fault never reached", err)
}

func crash(t *testing.T, p, op, point string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCrashChild$")
	cmd.Env = append(os.Environ(), "VOLUMI_QUEUE_CHILD=1", "VOLUMI_QUEUE_FIXTURE="+p, "VOLUMI_QUEUE_POINT="+point, "VOLUMI_QUEUE_OP="+op)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 27 {
		t.Fatal(err, string(output))
	}
}

func TestProcessLock(t *testing.T) {
	p := tmp(t)
	q := open(t, p, budget)
	must(t, q.Append(pending(1)))
	crash(t, p, "append", "busy")
	head(t, q, pending(1))
}

func TestCrashAndIOBoundaries(t *testing.T) {
	for _, op := range []string{"append", "ack"} {
		points := []string{"cursor-written", "cursor-synced", "cursor-renamed", "directory-synced"}
		if op == "append" {
			points = append(points, "data-written", "data-synced")
		}
		for _, point := range points {
			for _, exit := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/exit=%t", op, point, exit), func(t *testing.T) {
					p := tmp(t)
					q := open(t, p, budget)
					must(t, q.Append(pending(1)))
					must(t, q.Append(pending(2)))
					if exit {
						must(t, q.Close())
						crash(t, p, op, point)
					} else {
						q.fault = func(where string) error {
							if where == point {
								return syscall.ENOSPC
							}
							return nil
						}
						var err error
						if op == "append" {
							err = q.Append(pending(3))
						} else {
							err = q.Ack(pending(1).ID)
						}
						if !errors.Is(err, ErrUncertain) || !errors.Is(err, syscall.ENOSPC) {
							t.Fatal(err)
						}
						if _, _, e := q.Head(); !errors.Is(e, ErrUncertain) || !errors.Is(q.Append(pending(4)), ErrUncertain) || !errors.Is(q.Ack(pending(1).ID), ErrUncertain) {
							t.Fatal("missing fence")
						}
						must(t, q.Close())
					}
					q = open(t, p, budget)
					published := point == "cursor-renamed" || point == "directory-synced"
					if op != "ack" || !published {
						head(t, q, pending(1))
						must(t, q.Ack(pending(1).ID))
					}
					head(t, q, pending(2))
					must(t, q.Ack(pending(2).ID))
					if op == "append" && published {
						head(t, q, pending(3))
						must(t, q.Ack(pending(3).ID))
					}
					empty(t, q)
				})
			}
		}
	}
}

func TestPartialWrappedAppend(t *testing.T) {
	p := tmp(t)
	raw, err := json.Marshal(pending(1))
	must(t, err)
	cap := int64(2*(len(raw)+frameHeader) + 3)
	q := open(t, p, cap)
	must(t, q.Append(pending(1)))
	must(t, q.Append(pending(2)))
	must(t, q.Ack(pending(1).ID))
	// Only three length-prefix bytes fit before the wrap. Stop before the
	// second segment overwrites any previously acknowledged space.
	q.fault = func(point string) error {
		if point == "data-written" {
			return syscall.EIO
		}
		return nil
	}
	if err = q.Append(pending(3)); !errors.Is(err, ErrUncertain) || !errors.Is(err, syscall.EIO) {
		t.Fatal(err)
	}
	must(t, q.Close())
	q = open(t, p, cap)
	head(t, q, pending(2))
	must(t, q.Append(pending(3)))
	must(t, q.Close())
	q = open(t, p, cap)
	head(t, q, pending(2))
	must(t, q.Ack(pending(2).ID))
	head(t, q, pending(3))
}

func TestTornScratchAndForeignFile(t *testing.T) {
	p := tmp(t)
	q := open(t, p, budget)
	must(t, q.Append(pending(1)))
	must(t, q.Close())
	must(t, os.WriteFile(filepath.Join(p, q.state.stage()), []byte("partial"), 0600))
	q = open(t, p, budget)
	head(t, q, pending(1))
	must(t, q.Append(pending(2)))
	must(t, q.Close())
	foreign := filepath.Join(p, "state.next-unknown")
	must(t, os.WriteFile(foreign, []byte("keep"), 0600))
	if q, err := Open(p, workspace, budget); err == nil {
		q.Close()
		t.Fatal("accepted foreign file")
	}
	contents, err := os.ReadFile(foreign)
	must(t, err)
	if string(contents) != "keep" {
		t.Fatal("modified foreign file")
	}
}
