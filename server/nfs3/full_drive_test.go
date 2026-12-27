package nfs3

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"volumi.local/server/bridge"
	"volumi.local/server/drive"
)

// A mounted client fills the drive, is told so, deletes one file at a time and
// can write again, without a reconnect.
func TestFullDriveRemove(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprint("held=", held), func(t *testing.T) {
			ctx := context.Background()
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			store, err := drive.CreateIndexed(filepath.Join(dir, "store"), 4<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			api := httptest.NewServer(heldStore(store, new(atomic.Bool)))
			defer api.Close()
			c, err := bridge.New(api.URL, "synthetic", strings.Repeat("ab", 32))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := c.Open(ctx, filepath.Join(dir, "journal"), false); err != nil {
				t.Fatal(err)
			}
			if held {
				if _, err := c.AcquireHold(ctx); err != nil {
					t.Fatal(err)
				}
			}
			b, root, err := NewDriveBackend(ctx, c)
			if err != nil {
				t.Fatal(err)
			}
			data := make([]byte, 60000)
			save := func(i int) uint32 {
				t.Helper()
				f, code := b.Do(ctx, Request{Proc: 8, Handle: root, Name: fmt.Sprint("f", i)})
				if code != 0 {
					return code
				}
				copy(data, fmt.Sprint("content ", i))
				copy(data[40000:], fmt.Sprint("content ", i))
				_, code = b.Do(ctx, Request{Proc: 7, Handle: f.Handle, Stability: 2, Count: uint32(len(data)), Data: data})
				return code
			}
			n, code := 0, uint32(0)
			for code == 0 {
				code = save(n)
				n++
			}
			n-- // refused at its creation, so it does not exist
			if code != 28 || n < 40 {
				t.Fatal(code, n)
			}
			for i := range n {
				if _, code := b.Do(ctx, Request{Proc: 12, Handle: root, Name: fmt.Sprint("f", i)}); code != 0 {
					t.Fatal("remove", i, code)
				}
			}
			for i := range 36 { // the spare room, 256 KiB here, stays free
				if code := save(1000 + i); code != 0 {
					t.Fatal("write after deleting", i, code)
				}
			}
		})
	}
}
