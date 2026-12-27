package nfs3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"testing"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// Another device removes a name first. The program hears "not found" instead
// of an input/output error, nothing else changes, and a late repeat of the call
// does not touch a newer file with that name. Other refusals keep their codes.
func TestRemoveOfAMissingName(t *testing.T) {
	for _, lanes := range []bool{true, false} {
		t.Run(fmt.Sprint("lanes=", lanes), func(t *testing.T) {
			r := newLaneRig(t, lanes)
			ctx := context.Background()
			elsewhere := func(op drive.Operation) {
				t.Helper()
				r.must(r.other.Apply(ctx, r.store.Status().Revision, op))
			}
			for proc, kind := range map[uint32]string{12: "unlink", 13: "rmdir"} {
				name := "gone-" + kind
				r.make(map[uint32]uint32{12: 8, 13: 9}[proc], r.root, name)
				elsewhere(drive.Operation{Kind: kind, Path: "/" + name})
				start := r.store.Status().Revision
				call := r.call(proc, named(r.root, name))
				first := r.conn.wait(r.conn.send(call))
				if status(first) != 2 {
					t.Fatal(kind, "of a missing name", status(first))
				}
				if state, err := r.client.VerifiedState(); err != nil || state != "idle" || r.store.Status().Revision != start {
					t.Fatal("changed something", state, err)
				}
				elsewhere(drive.Operation{Kind: map[uint32]string{12: "create", 13: "mkdir"}[proc], Path: "/" + name})
				if again := r.conn.wait(r.conn.send(call)); !bytes.Equal(again, first) || r.store.Status().Revision != start+1 {
					t.Fatal("the repeat ran again", status(again))
				}
				r.do(proc, 0, named(r.root, name)) // a new call finds the new file
			}

			// The same between the helper's look and its change.
			if lanes {
				r.make(8, r.root, "race")
				var once atomic.Bool
				race := func(q *http.Request) {
					if q.Method == "POST" && once.CompareAndSwap(false, true) {
						if err := r.other.Apply(ctx, r.store.Status().Revision, drive.Operation{Kind: "unlink", Path: "/race"}); err != nil {
							t.Error(err)
						}
					}
				}
				r.before.Store(&race)
				got := uint32(jukebox)
				for try := 0; got == jukebox && try < 5; try++ {
					got = status(r.conn.wait(r.conn.send(r.call(12, named(r.root, "race")))))
				}
				r.before.Store(nil)
				if got != 2 || !once.Load() {
					t.Fatal("removed during the call", got)
				}
			}

			// Refusals for another reason.
			dir := r.make(9, r.root, "full")
			r.make(8, dir, "file")
			r.do(13, 66, named(r.root, "full"))
			elsewhere(drive.Operation{Kind: "chmod", Path: "/full", Mode: 0500})
			start := r.store.Status().Revision
			reply := r.conn.wait(r.conn.send(r.call(12, named(dir, "file"))))
			if got := status(reply); got == 0 || got == 2 || r.store.Status().Revision != start {
				t.Fatal("protected folder", got)
			}
		})
	}
	for _, unsure := range []error{bridge.ErrPending, bridge.ErrJournal} {
		if got := backendStatus(errors.Join(os.ErrNotExist, unsure)); got != 5 {
			t.Fatal("not durable, but reported as", got)
		}
	}
}
