package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Kills at any moment around overlapping unstable writes, truncations and
// commits. The client sends nothing twice unless its answer was lost.
func TestSuperviseUnstableWrites(t *testing.T) {
	t.Parallel()
	for seed := range int64(3) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.calm = "0s"
			r.mount()
			k, rng := r.client, rand.New(rand.NewSource(seed))
			var handles []string
			var want [][]byte
			for i := range 5 {
				handles = append(handles, k.create(r.root, fmt.Sprint("f", i)))
				want = append(want, nil)
			}
			verifier, kills := k.commit(handles[0]), 0
			for step := range 500 {
				if step%8 == 0 {
					kills++
					if pid := r.worker(); pid != 0 {
						time.AfterFunc(time.Duration(rng.Intn(3000))*time.Microsecond, func() { syscall.Kill(pid, syscall.SIGKILL) })
					}
				}
				i := rng.Intn(len(handles))
				switch n := rng.Intn(10); {
				case n < 7:
					data := make([]byte, 1+rng.Intn(20000))
					rng.Read(data)
					off := rng.Intn(60000)
					stable := uint32(0)
					if n == 0 {
						stable = 2
					}
					if k.write(handles[i], off, data, stable) != verifier {
						t.Fatal("another verifier")
					}
					if grow := off + len(data) - len(want[i]); grow > 0 {
						want[i] = append(want[i], make([]byte, grow)...)
					}
					copy(want[i][off:], data)
				case n == 7:
					size := rng.Intn(50000)
					k.ok(2, opaque(handles[i]), words(0, 0, 0, 1, 0, uint32(size), 0, 0, 0))
					want[i] = append(want[i], make([]byte, max(0, size-len(want[i])))...)[:size]
				case n == 8:
					if k.commit(handles[i]) != verifier {
						t.Fatal("another verifier")
					}
				default:
					if got := k.read(handles[i], 0, 1<<20); !bytes.Equal(got, want[i]) {
						t.Fatal(step, "content", len(got), len(want[i]))
					}
				}
			}
			for i, h := range handles {
				k.commit(h)
				if !bytes.Equal(k.read(h, 0, 1<<20), want[i]) {
					t.Fatal("content of ", i)
				}
			}
			r.until("sync", func() bool { return r.control("sync-status")["state"] == "synced" })
			r.crash() // what remains is what the server has
			for i, h := range handles {
				if !bytes.Equal(k.read(h, 0, 1<<20), want[i]) {
					t.Fatal("server content of ", i)
				}
			}
			r.unmount()
			r.cmd.Process.Signal(os.Interrupt)
			if err := r.cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(r.journal, writesFile)); !os.IsNotExist(err) {
				t.Fatal("accepted writes outlived their mount", err)
			}
			t.Logf("%d kills, %d postponed calls", kills, k.waits)
		})
	}
}

// "synced" is never said about bytes that wait for a COMMIT, and they do not
// wait for ever.
func TestSuperviseIdleWrites(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.mount()
	h := r.client.create(r.root, "f")
	r.until("sync", func() bool { return r.control("sync-status")["state"] == "synced" })
	r.client.write(h, 0, []byte("no commit"), 0)
	if s := r.control("sync-status"); s["state"] != "syncing" || s["unsavedBytes"] != 9.0 {
		t.Fatal(s)
	}
	r.until("a save without COMMIT", func() bool {
		s := r.control("sync-status")
		return s["state"] == "synced" && s["unsavedBytes"] == 0.0
	})
	r.unmount()
	r.cmd.Process.Signal(os.Interrupt)
	if err := r.cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

// A mount from a helper without the log gets one, damage stops it visibly, and
// a write cut off by the crash was never answered.
func TestSuperviseWritesUpgradeAndDamage(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.mount()
	k := r.client
	h := k.create(r.root, "f")
	name, writes := filepath.Join(r.journal, identityFile), filepath.Join(r.journal, writesFile)
	raw, _ := os.ReadFile(name)
	var old map[string]any
	json.Unmarshal(raw, &old)
	if old["writes"] != true {
		t.Fatal(string(raw))
	}
	delete(old, "writes")
	raw, _ = json.Marshal(old)
	os.WriteFile(name, raw, 0600)
	os.Remove(writes)
	r.replace()
	k.write(h, 0, []byte("accepted"), 0)
	f, err := os.OpenFile(writes, os.O_RDWR|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.Write([]byte("cut off"))
	r.replace()
	if got := k.read(h, 0, 100); string(got) != "accepted" {
		t.Fatalf("%q", got)
	}
	info, _ := f.Stat()
	flip := func() {
		g, _ := os.OpenFile(writes, os.O_RDWR, 0)
		defer g.Close()
		one := make([]byte, 1)
		g.ReadAt(one, info.Size()-35)
		g.WriteAt([]byte{one[0] ^ 1}, info.Size()-35)
	}
	flip()
	r.crash()
	r.until("a stop that a person can see", func() bool { return r.control("sync-status")["state"] == "blocked" })
	flip()
	r.until("recovery", func() bool {
		return r.control("sync-status")["state"] != "blocked" && r.control("sync-status")["state"] != "recovering"
	})
	if got := k.read(h, 0, 100); string(got) != "accepted" {
		t.Fatalf("%q", got)
	}
	k.commit(h)
	r.unmount()
	r.cmd.Process.Signal(os.Interrupt)
	if err := r.cmd.Wait(); err != nil {
		t.Fatal(err, r.stderr.String())
	}
}
