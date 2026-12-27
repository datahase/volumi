package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type sent struct {
	what        string
	call, reply []byte
}

// round makes one call of every kind that must not run twice.
func (r *rig) round(tag string) (out []sent) {
	k := r.client
	keep := func(what string, proc uint32, args ...[]byte) {
		r.t.Helper()
		k.ok(proc, args...)
		reply := k.repeat(k.last) // the same helper
		out = append(out, sent{what + " " + tag, k.last, reply})
	}
	root := opaque(r.root)
	attrs := words(1, 0644, 0, 0, 0, 0, 0)
	keep("create", 8, root, opaque("c"+tag), words(1), attrs)
	h := string(out[0].reply[28+8 : 28+40])
	keep("write", 7, opaque(h), words(0, 0, 4, 2), opaque("data"))
	keep("setattr", 2, opaque(h), words(1, 0600, 0, 0, 1, 0, 2, 0, 0, 0)[:0], words(1, 0600, 0, 0, 0, 0, 0, 0))
	keep("mkdir", 9, root, opaque("d"+tag), words(1, 0755, 0, 0, 0, 0, 0))
	keep("link", 15, opaque(h), root, opaque("l"+tag))
	keep("rename", 14, root, opaque("c"+tag), root, opaque("r"+tag))
	keep("remove", 12, root, opaque("l"+tag))
	keep("rmdir", 13, root, opaque("d"+tag))
	return out
}

func (r *rig) same(when string, calls []sent) {
	r.t.Helper()
	for _, c := range calls {
		if got := r.client.repeat(c.call); !bytes.Equal(got, c.reply) {
			r.t.Errorf("%s: repeated %s: %x, first %x", when, c.what, got, c.reply)
		}
	}
}

// Every call answered by a dead helper gets the same bytes again: from the
// next helper, while it still waits for the server, after its changes were
// sent and dropped from the journal, and from the supervisor between helpers.
func TestSuperviseRepeatedCalls(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.mount()
	all := r.round("a")
	r.replace()
	r.same("next helper", all)
	r.until("sync", func() bool { return r.control("sync-status")["state"] == "synced" })
	r.down.Store(true)
	r.replace()
	r.same("server away", all)
	// A new number for the same name is a new call, and waits.
	if status := binary.BigEndian.Uint32(r.client.send(100003, 12, bytes.Join([][]byte{opaque(r.root), opaque("ra")}, nil))[24:]); status != 10008 {
		t.Fatal("status ", status)
	}
	r.down.Store(false)
	all = append(all, r.round("b")...)

	origin := filepath.Join(r.journal, "writer-origin")
	if err := os.Chmod(origin, 0); err != nil {
		t.Fatal(err)
	}
	r.crash()
	r.until("the supervisor to answer", func() bool { return strings.Count(r.stderr.String(), "helper died") >= 4 && r.worker() == 0 })
	r.same("supervisor", all)
	os.Chmod(origin, 0600)
	r.until("a helper", func() bool { return r.control("sync-status")["state"] == "synced" })
	r.same("after the pause", all)
	r.unmount()
	r.cmd.Process.Kill()
	r.cmd.Wait()
}

// Names are used again after a crash, by new calls whose numbers have started
// over. Then calls from before the crash arrive once more. They get their old
// answers and touch nothing.
func TestSuperviseLateOldCalls(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.mount()
	k, root := r.client, opaque(r.root)
	k.xid = ^uint32(0) - 4
	all := r.round("a")
	if k.xid > 1000 {
		t.Fatal("the numbers did not start over", k.xid)
	}
	r.crash()
	attrs := words(1, 0644, 0, 0, 0, 0, 0)
	k.ok(12, root, opaque("ra")) // the renamed file, created and written before
	k.ok(8, root, opaque("ca"), words(1), attrs)
	k.ok(8, root, opaque("la"), words(1), attrs)
	k.mkdir(r.root, "da")
	synced := func() bool { return r.control("sync-status")["state"] == "synced" }
	r.until("sync", synced)
	before := r.store.Status()
	for range 3 {
		r.same("late", all)
		r.replace()
	}
	r.same("late", all)
	r.until("sync", synced)
	if after := r.store.Status(); after != before {
		t.Fatal("an old call changed the drive", before, after)
	}
	for _, name := range []string{"ca", "la", "da"} {
		k.ok(3, root, opaque(name))
	}
	r.unmount()
	r.cmd.Process.Kill()
	r.cmd.Wait()
}

// Random kills around calls whose second run would fail. The client sees only
// success, and the names end up exactly as asked.
func TestSuperviseCrashDuringCalls(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.calm = "0s"
	r.mount()
	k, rng := r.client, rand.New(rand.NewSource(11))
	root := opaque(r.root)
	attrs := words(1, 0644, 0, 0, 0, 0, 0)
	kills := 0
	for i := range 90 {
		if i%2 == 0 {
			kills++
			if pid := r.worker(); pid != 0 {
				p, _ := os.FindProcess(pid)
				time.AfterFunc(time.Duration(rng.Intn(4000))*time.Microsecond, func() { p.Kill() })
			}
		}
		a, b := fmt.Sprint("a", i), fmt.Sprint("b", i)
		k.ok(8, root, opaque(a), words(1), attrs) // guarded: fails when repeated
		k.rename(r.root, a, r.root, b)
		if i%3 != 0 {
			k.ok(12, root, opaque(b))
		}
	}
	r.until("sync", func() bool { return r.control("sync-status")["state"] == "synced" })
	page := httptest.NewRecorder()
	r.store.ServeHTTP(page, httptest.NewRequest("GET", "/v1/list?path=/", nil))
	list := page.Body.String()
	for i := range 90 {
		if strings.Contains(list, fmt.Sprintf(`"path":"/b%d"`, i)) != (i%3 == 0) || strings.Contains(list, `"path":"/a`) {
			t.Fatal("name ", i, list)
		}
	}
	t.Logf("%d kills, %d postponed calls", kills, k.waits)
}

// A mount from a helper without saved replies continues, and has them from
// then on. Damaged ones stop the mount instead of running calls twice.
func TestSuperviseRepliesUpgradeAndDamage(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.mount()
	name := filepath.Join(r.journal, identityFile)
	raw, _ := os.ReadFile(name)
	var old map[string]any
	json.Unmarshal(raw, &old)
	if old["replies"] != true {
		t.Fatal(string(raw))
	}
	delete(old, "replies")
	raw, _ = json.Marshal(old)
	os.WriteFile(name, raw, 0600)
	replies := filepath.Join(r.journal, repliesFile)
	os.Remove(replies)
	r.replace()
	r.client.ok(1, opaque(r.root))
	all := r.round("u")
	r.replace()
	r.same("upgraded", all)

	f, err := os.OpenFile(replies, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	good := make([]byte, 1)
	f.ReadAt(good, 200)
	f.WriteAt([]byte{good[0] ^ 1}, 200)
	r.crash()
	r.until("a stop that a person can see", func() bool { return r.control("sync-status")["state"] == "blocked" })
	f.WriteAt(good, 200)
	r.until("recovery", func() bool { return r.control("sync-status")["state"] == "synced" })
	r.same("repaired", all)
	r.unmount()
	r.cmd.Process.Signal(os.Interrupt)
	if err := r.cmd.Wait(); err != nil {
		t.Fatal(err, r.stderr.String())
	}
	if _, err := os.Stat(replies); !os.IsNotExist(err) {
		t.Fatal("replies outlived their mount", err)
	}
}
