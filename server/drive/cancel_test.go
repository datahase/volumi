package drive

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"syscall"
	"testing"
)

// lateCancel is cancelled at its nth check, as a client may vanish anywhere.
type lateCancel struct {
	context.Context
	left int
}

func (c *lateCancel) Err() error {
	if c.left--; c.left < 0 {
		return context.Canceled
	}
	return nil
}

// A client that disconnects during the stable check once froze the store for
// every later request, until the server was restarted.
func TestCancelledBarrierDoesNotFreeze(t *testing.T) {
	s, err := CreateJournal(filepath.Join(t.TempDir(), "store"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := range 3 {
		op := Operation{Kind: "create", Path: fmt.Sprint("/f", i), Data: []byte(fmt.Sprint(i))}
		if w := request(s, "/v1/mutations", mutation(fmt.Sprint("m", i), uint64(i), op)); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	stopped := 0
	for n := 0; ; n++ {
		err := s.checkedBarrier(&lateCancel{context.Background(), n}, 0, nil)
		if s.frozen {
			t.Fatal("frozen by a cancellation at check ", n, err)
		}
		if err == nil {
			break
		}
		stopped++
	}
	if stopped < 4 {
		t.Fatal("the check never stopped inside", stopped)
	}
	if !cancelled(errors.Join(context.Canceled)) || cancelled(errors.Join(context.Canceled, syscall.EIO)) || cancelled(corrupt) {
		t.Fatal("a real failure was taken for a cancellation")
	}
}
