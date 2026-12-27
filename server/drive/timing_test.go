package drive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestDirectoryPredecessorFencesStagedCatalog(t *testing.T) {
	for _, fail := range []string{"", "catalog-sync", "open"} {
		t.Run("prior-error-"+fail, func(t *testing.T) {
			s := fixture(t)
			body := mutation("seed", 0, Operation{Kind: "create", Path: "/file", Data: []byte("previous")})
			receipt := check[Receipt](t, s, mutations, body)
			path := filepath.Join(s.root, "catalog")
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if fail == "open" {
				if err := os.WriteFile(filepath.Join(s.root, "pending"), []byte("stale"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			reachedSync := false
			s.fault = func(stage string) error {
				if stage == "catalog-sync" {
					reachedSync = true
					if fail == stage {
						return syscall.ENOSPC
					}
				}
				if stage == "catalog-rename" {
					t.Fatal("attempted to publish before blob directory success")
				}
				return nil
			}
			result := make(chan error, 1)
			result <- syscall.EIO
			err = s.installOrdered("catalog", []byte("uncommitted"), result, nil)
			if !errors.Is(err, uncertain) || !s.frozen || len(result) != 0 || reachedSync != (fail != "open") {
				t.Fatal(err, s.frozen, reachedSync)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("catalog changed", err)
			}
			s = reopen(t, s)
			exact(t, s, "/file", []byte("previous"))
			if check[Receipt](t, s, mutations, body) != receipt {
				t.Fatal("replay mismatch")
			}
		})
	}
}

func TestDriveTimingCoverage(t *testing.T) {
	for _, serial := range []string{"0", "1"} {
		t.Run("serial-"+serial, func(t *testing.T) {
			t.Setenv("VOLUMI_DRIVE_TIMING", "1")
			t.Setenv("VOLUMI_DRIVE_SERIAL", serial)
			s := fixture(t)
			if s.serialBarrier != (serial == "1") {
				t.Fatal("wrong control")
			}
			check[Receipt](t, s, mutations, mutation("put", 0, Operation{Kind: "create", Path: "/file", Data: []byte("abc")}))
			if err := s.syncScopeLocked(context.Background(), stat(t, s, "/file").Inode); err != nil {
				t.Fatal(err)
			}
			if err := s.VerifyStable(context.Background(), 1); err != nil {
				t.Fatal(err)
			}
			for k, n := range map[string]uint64{"publishCalls": 2, "blobSyncCalls": 1, "blobWriteBytes": 3, "blobDirSyncCalls": 1, "catalogSyncCalls": 2, "catalogDirSyncCalls": 2, "catalogRenameCalls": 2, "fileBarrierCalls": 1, "wholeBarrierCalls": 1, "stable-blobSyncCalls": 2, "stable-catalogSyncCalls": 2, "barrierDirSyncCalls": 2} {
				if got := s.timing.metrics[k]; got != n {
					t.Fatalf("%s = %d, want %d", k, got, n)
				}
			}
		})
	}
}

// Isolate publication + explicit file COMMIT without a bridge or NFS client.
// Use short bounded runs (e.g. -benchtime=48x) on an empty private store.
func BenchmarkCreateAndCommit(b *testing.B) {
	for _, serial := range []string{"1", "0"} {
		b.Run("serial-"+serial, func(b *testing.B) {
			b.Setenv("VOLUMI_DRIVE_SERIAL", serial)
			b.Setenv("VOLUMI_DRIVE_TIMING", "1")
			s, err := Open(filepath.Join(b.TempDir(), "fixture"), fixtureQuota)
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				id := fmt.Sprintf("id%d", i)
				body := mutation(id, uint64(i), Operation{Kind: "create", Path: "/" + id, Data: bytes.Repeat([]byte(id), 256)})
				res := request(s, mutations, body)
				if res.Code != 200 {
					b.Fatal(res.Code)
				}
				if err = s.syncScopeLocked(context.Background(), s.state.Live.Paths["/"+id]); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			for _, key := range []string{"publish", "fileBarrier", "blobDirSync", "catalogSync", "catalogDirSync"} {
				b.ReportMetric(float64(s.timing.metrics[key+"NS"])/float64(b.N)/1000, key+"-us")
			}
		})
	}
}
