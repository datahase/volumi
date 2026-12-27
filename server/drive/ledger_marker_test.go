package drive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func markerFixture(t *testing.T) *Store {
	t.Helper()
	t.Setenv("VOLUMI_DRIVE_MARKER", "1")
	s := journalFixture(t)
	if s.ledger.head.Format != markerFormat {
		t.Fatal("not marker format")
	}
	t.Setenv("VOLUMI_DRIVE_MARKER", "0") // reopening is always selected by disk
	return s
}

func TestMarkerRoundTrip(t *testing.T) {
	s := markerFixture(t)
	h := s.ledger.head
	name := markerName(h)
	if got, err := parseMarker(h, name); err != nil || got != h {
		t.Fatal(got, err)
	}
	for i := range name {
		if _, err := parseMarker(h, name[:i]); err == nil {
			t.Fatal("prefix", i)
		}
		bad := []byte(name)
		bad[i] ^= 1
		if _, err := parseMarker(h, string(bad)); err == nil {
			t.Fatal("changed", i)
		}
	}
	other := h
	other.Quota++
	if _, err := parseMarker(other, name); err == nil {
		t.Fatal("quota mismatch")
	}
	other = h
	other.Checkpoint = digest([]byte("different"))
	if _, err := parseMarker(other, name); err == nil {
		t.Fatal("checkpoint mismatch")
	}
}

func TestMarkerRecovery(t *testing.T) {
	for _, stage := range []string{"log-write", "log-sync", "marker-rename", "marker-directory", "after-sync"} {
		t.Run(stage, func(t *testing.T) {
			s := markerFixture(t)
			base := s.catalogHash
			first := mutation("a", 0, Operation{Kind: "create", Path: "/f", Data: []byte("old")})
			receipt := check[Receipt](t, s, mutations, first)
			before := s.ledger.head
			body := mutation("b", 1, Operation{Kind: "replace", Path: "/f", Data: []byte("new")})
			s.fault = func(at string) error {
				if at == stage {
					return syscall.EIO
				}
				return nil
			}
			if stage == "after-sync" {
				s.ledger.syncAppend = func(f *os.File) error { return errors.Join(f.Sync(), syscall.EIO) }
			}
			expectFailure(t, s, mutations, body, uncertain)
			if !s.frozen || s.Status().Revision != 1 || s.ledger.head != before {
				t.Fatal("missing fence")
			}
			s = reopen(t, s)
			if check[Receipt](t, s, mutations, first) != receipt {
				t.Fatal("lost previous receipt")
			}
			if stage == "marker-directory" {
				exact(t, s, "/f", []byte("new"))
				if s.Status().Revision != 2 {
					t.Fatal("missing head")
				}
			} else {
				exact(t, s, "/f", []byte("old"))
				if s.Status().Revision != 1 {
					t.Fatal("published on failure")
				}
				expectFailure(t, s, mutations+"/b", nil, missing)
			}
			previousFile := filepath.Join(s.root, before.File)
			suffix, err := os.ReadFile(previousFile)
			if err != nil {
				t.Fatal(err)
			}
			ack := check[Receipt](t, s, mutations, body)
			s = reopen(t, s)
			if ack.Revision != 2 || check[Receipt](t, s, mutations, body) != ack || s.catalogHash != base {
				t.Fatal("replayed twice or rewrote bootstrap")
			}
			if stage != "log-write" {
				got, err := os.ReadFile(previousFile)
				if err != nil || !bytes.Equal(got, suffix) {
					t.Fatal("changed failed suffix", err)
				}
			}
			exact(t, s, "/f", []byte("new"))
			if err := s.VerifyStable(context.Background(), 2); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMarkerDamage(t *testing.T) {
	for _, damage := range []string{"extra", "missing", "symlink", "hardlink", "dir-symlink", "damaged-name", "nonempty", "permissions"} {
		t.Run(damage, func(t *testing.T) {
			s := markerFixture(t)
			check[Receipt](t, s, mutations, mutation("a", 0, Operation{Kind: "create", Path: "/f", Data: []byte("keep")}))
			dir := filepath.Join(s.root, markerDir)
			marker := filepath.Join(dir, markerName(s.ledger.head))
			displaced := filepath.Join(filepath.Dir(s.root), "retained")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch damage {
			case "extra":
				must(os.WriteFile(filepath.Join(dir, "extra"), nil, 0600))
			case "missing":
				must(os.Rename(marker, displaced))
			case "symlink":
				must(os.Rename(marker, displaced))
				must(os.Symlink(displaced, marker))
			case "hardlink":
				must(os.Link(marker, displaced))
			case "dir-symlink":
				must(os.Rename(dir, displaced))
				must(os.Symlink(displaced, dir))
			case "damaged-name":
				must(os.Rename(marker, marker+"a"))
			case "nonempty":
				must(os.WriteFile(marker, []byte{1}, 0600))
			case "permissions":
				must(os.Chmod(marker, 0644))
			}
			if s.VerifyStable(context.Background(), 1) == nil {
				t.Fatal("verified damage")
			}
			expectFailure(t, s, mutations, mutation("later", 1, Operation{Kind: "write", Path: "/f", Data: []byte("next")}), "EIO")
			must(s.Close())
			if reopened, err := OpenExisting(s.root, fixtureQuota); err == nil {
				reopened.Close()
				t.Fatal("reopened damaged marker")
			}
		})
	}
}

func TestMarkerProcessExit(t *testing.T) {
	body := mutation("b", 1, Operation{Kind: "replace", Path: "/f", Data: []byte("new")})
	if root := os.Getenv("VOLUMI_MARKER_CHILD"); root != "" {
		if !strings.HasPrefix(filepath.Base(filepath.Dir(filepath.Dir(root))), "TestMarkerProcessExit") || filepath.Base(root) != "store" {
			os.Exit(18)
		}
		s, err := OpenExisting(root, fixtureQuota)
		if err != nil || s.ledger == nil || s.ledger.head.Format != markerFormat {
			os.Exit(19)
		}
		stage := os.Getenv("VOLUMI_MARKER_STAGE")
		s.fault = func(at string) error {
			if at == stage {
				os.Exit(77)
			}
			return nil
		}
		if request(s, mutations, body).Code == 200 && stage == "ack" {
			os.Exit(77)
		}
		os.Exit(20)
	}
	for _, stage := range []string{"log-write", "log-sync", "marker-rename", "marker-directory", "ack"} {
		s := markerFixture(t)
		check[Receipt](t, s, mutations, mutation("a", 0, Operation{Kind: "create", Path: "/f", Data: []byte("old")}))
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMarkerProcessExit$")
		cmd.Env = append(os.Environ(), "VOLUMI_MARKER_CHILD="+s.root, "VOLUMI_MARKER_STAGE="+stage)
		err := cmd.Run()
		cancel()
		if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 77 {
			t.Fatal(stage, err)
		}
		s = reopen(t, s)
		if stage == "marker-directory" || stage == "ack" {
			exact(t, s, "/f", []byte("new"))
			if s.Status().Revision != 2 {
				t.Fatal(stage)
			}
		} else {
			exact(t, s, "/f", []byte("old"))
			if s.Status().Revision != 1 {
				t.Fatal(stage)
			}
		}
		ack := check[Receipt](t, s, mutations, body)
		s = reopen(t, s)
		if check[Receipt](t, s, mutations, body) != ack || ack.Revision != 2 {
			t.Fatal("duplicate", stage)
		}
		exact(t, s, "/f", []byte("new"))
	}
}

// Hold the work constant per pair, excluding setup, final verification and
// reopen. Report separately from native mounted workloads.
func TestMarkerSerialProbe(t *testing.T) {
	for _, marker := range []string{"0", "1"} {
		t.Run(marker, func(t *testing.T) {
			t.Setenv("VOLUMI_DRIVE_MARKER", marker)
			t.Setenv("VOLUMI_DRIVE_TIMING", "1")
			t.Setenv("VOLUMI_DRIVE_PIPELINE", "0")
			s := journalFixture(t)
			m := s.timing.metrics
			start := time.Now()
			const count = 16
			for i := range count {
				name := fmt.Sprintf("/f%d", i)
				mode := uint32(0600)
				for j, op := range []Operation{{Kind: "create", Path: name}, {Kind: "setattr", Path: name, SetMode: &mode}, {Kind: "write", Path: name, Data: bytes.Repeat([]byte{byte(i)}, 4096)}} {
					rev := uint64(i*3 + j)
					check[Receipt](t, s, mutations, mutation(fmt.Sprintf("id%d", rev), rev, op))
				}
				if err := s.syncScopeLocked(context.Background(), s.state.Live.Paths[name]); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("serial marker=%s workload=%s publications=%d head_sync=%d marker_dir_sync=%d file_barriers=%d", marker, time.Since(start), m["publishCalls"], m["catalogSyncCalls"], m["markerDirSyncCalls"], m["fileBarrierCalls"])
			if m["fileBarrierCalls"] != count || m["publishCalls"] != count*3 {
				t.Fatal("missing operation")
			}
			if marker == "1" && (m["catalogSyncCalls"] != 1 || m["markerDirSyncCalls"] != count*3) {
				t.Fatal("missing marker sync")
			}
			if marker == "0" && m["catalogSyncCalls"] != count*3+1 {
				t.Fatal("missing catalog sync")
			}
			before := s.Status()
			s = reopen(t, s)
			if s.Status() != before {
				t.Fatal(s.Status(), before)
			}
			for i := range count {
				exact(t, s, fmt.Sprintf("/f%d", i), bytes.Repeat([]byte{byte(i)}, 4096))
			}
			if err := s.VerifyStable(context.Background(), count*3); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMarkerDisplacedDuringPublication(t *testing.T) {
	for _, stage := range []string{"marker-rename", "marker-directory"} {
		t.Run(stage, func(t *testing.T) {
			s := markerFixture(t)
			check[Receipt](t, s, mutations, mutation("a", 0, Operation{Kind: "create", Path: "/f", Data: []byte("keep")}))
			dir := filepath.Join(s.root, markerDir)
			retained := filepath.Join(filepath.Dir(s.root), "retained")
			head := s.ledger.head
			s.fault = func(at string) error {
				if at != stage {
					return nil
				}
				if err := os.Rename(dir, retained); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(retained, dir); err != nil {
					t.Fatal(err)
				}
				return nil
			}
			expectFailure(t, s, mutations, mutation("b", 1, Operation{Kind: "replace", Path: "/f", Data: []byte("new")}), uncertain)
			if !s.frozen || s.Status().Revision != 1 || s.ledger.head != head {
				t.Fatal("unverified publication escaped fence")
			}
			if stage == "marker-rename" {
				if _, err := os.Lstat(filepath.Join(retained, markerName(head))); err != nil {
					t.Fatal("followed displaced directory", err)
				}
			}
		})
	}
}
