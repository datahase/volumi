package nfs3

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"volumi.local/server/drive"
)

func (d *fullDrive) resize(h []byte, size int64) uint32 {
	n := uint64(size)
	_, code := d.b.Do(context.Background(), Request{Proc: 2, Handle: h, Size: &n})
	return code
}

func (d *fullDrive) free(t *testing.T) int64 {
	t.Helper()
	left, known, err := d.c.Room(context.Background())
	if err != nil || !known {
		t.Fatal(known, err)
	}
	return left
}

// fill saves whole files until one more is refused, and returns them.
func (d *fullDrive) fill(t *testing.T) (files [][]byte) {
	t.Helper()
	for i := 0; i < 500; i++ {
		h, code := d.create(fmt.Sprint("f", i))
		if code == 28 {
			return files
		}
		if code == 0 {
			code = d.write(h, 0, unlike(200000, i))
		}
		if code != 0 {
			t.Fatal("a write was refused after its file was accepted", i, code)
		}
		files = append(files, h)
	}
	t.Fatal("never full")
	return nil
}

// A program that sets the size first learns at once that the drive is too
// small. No data of it waits in macOS then.
func TestSpareRoomRefusesLongerFiles(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprint("held=", held), func(t *testing.T) {
			t.Parallel()
			d := newFullDrive(t, drive.CreateIndexed, 32<<20, held)
			d.b.EnableRoomCheck()
			h, code := d.create("f")
			if code != 0 || d.write(h, 0, unlike(200000, 1)) != 0 {
				t.Fatal(code)
			}
			// The server reports a little less than it takes.
			if code := d.resize(h, 200000+d.free(t)+2<<20); code != 28 {
				t.Fatal("too long", code)
			}
			if _, code := d.create("small"); code != 0 {
				t.Fatal("a small file was refused because of the long one", code)
			}
			out, code := d.b.Do(context.Background(), Request{Proc: 6, Handle: h, Count: 200000})
			if code != 0 || !out.EOF || !bytes.Equal(out.Data, unlike(200000, 1)) {
				t.Fatal("the refusal changed the file", code)
			}
			if code := d.resize(h, 200000+d.free(t)/2); code != 0 {
				t.Fatal("long enough", code)
			}
		})
	}
}

// Helpers from before the larger spare room, or with an outdated count, still
// get the refusal at the creation, from the server.
func TestSpareRoomWithOlderOrStaleHelper(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprint("stale=", stale), func(t *testing.T) {
			t.Parallel()
			d := newFullDrive(t, drive.CreateIndexed, 32<<20, false)
			if stale {
				d.b.EnableRoomCheck()
			}
			files := d.fill(t)
			if left := d.free(t); left > 0 {
				t.Fatal("refused with room", left)
			}
			for i, late := 0, 0; i < 3; late++ {
				if stale {
					d.b.room.known, d.b.room.full, d.b.room.left, d.b.room.at = true, false, 1<<40, time.Now()
				}
				h, code := d.create(fmt.Sprint("late", late))
				if code == 0 && stale && late < 6 { // less than was reported as used up
					if code := d.write(h, 0, unlike(200000, 5000+late)); code != 0 {
						t.Fatal("a write was refused after its file was accepted", code)
					}
					continue
				}
				if code != 28 {
					t.Fatal("a new file took the spare room", late, code)
				}
				if code := d.write(files[i], 200000, unlike(200000, 9000+i)); code != 0 {
					t.Fatal("an open file could not be finished", code)
				}
				i++
			}
		})
	}
}
