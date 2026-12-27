package drive

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Delay the actual append sync until the temporary head has already been
// written. A late sync error must never make that staged head authoritative.
func TestLedgerPipeline(t *testing.T) {
	for _, scenario := range []string{"success", "late-error", "both-fail", "head-fails"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("VOLUMI_DRIVE_SERIAL", "0")
			t.Setenv("VOLUMI_DRIVE_PIPELINE", "1")
			s := journalFixture(t)
			first := mutation("first", 0, Operation{Kind: "create", Path: "/f", Data: []byte("old")})
			receipt := check[Receipt](t, s, mutations, first)
			path := filepath.Join(s.root, "catalog")
			old, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			staged, finished := make(chan struct{}), make(chan struct{})
			s.ledger.syncAppend = func(f *os.File) error {
				defer close(finished)
				select {
				case <-staged:
				case <-time.After(3 * time.Second):
					t.Error("catalog staging did not overlap append sync")
					return syscall.EIO
				}
				if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(old, raw) {
					t.Error("head published before append sync", err)
				}
				if err := f.Sync(); err != nil {
					return err
				}
				if scenario == "late-error" || scenario == "both-fail" {
					return syscall.EIO
				}
				return nil
			}
			renamed := false
			s.fault = func(stage string) error {
				switch stage {
				case "catalog-sync":
					close(staged)
					if scenario == "both-fail" || scenario == "head-fails" {
						return syscall.ENOSPC
					}
				case "catalog-rename":
					renamed = true
					select {
					case <-finished:
					default:
						t.Error("rename before completion")
					}
				}
				return nil
			}
			body := mutation("second", 1, Operation{Kind: "replace", Path: "/f", Data: []byte("new")})
			if scenario == "success" {
				check[Receipt](t, s, mutations, body)
			} else {
				expectFailure(t, s, mutations, body, uncertain)
			}
			select {
			case <-finished:
			default:
				t.Fatal("worker escaped store lock")
			}
			if renamed != (scenario == "success") || s.frozen != (scenario != "success") {
				t.Fatal("unexpected publication", renamed, s.frozen)
			}
			s = reopen(t, s)
			if check[Receipt](t, s, mutations, first) != receipt {
				t.Fatal("lost prior receipt")
			}
			if scenario != "success" {
				exact(t, s, "/f", []byte("old"))
				expectFailure(t, s, mutations+"/second", nil, missing)
			} else {
				exact(t, s, "/f", []byte("new"))
			}
			second := check[Receipt](t, s, mutations, body)
			s = reopen(t, s)
			if second.Revision != 2 || check[Receipt](t, s, mutations, body) != second {
				t.Fatal("replay")
			}
			exact(t, s, "/f", []byte("new"))
			if err := s.VerifyStable(context.Background(), 2); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func BenchmarkLedgerPublish(b *testing.B) {
	for _, serial := range []string{"1", "0"} {
		b.Run("serial-"+serial, func(b *testing.B) {
			b.Setenv("VOLUMI_DRIVE_SERIAL", serial)
			b.Setenv("VOLUMI_DRIVE_PIPELINE", "1")
			s, err := CreateJournal(filepath.Join(b.TempDir(), "store"), fixtureQuota)
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				id := fmt.Sprintf("id%d", i)
				body := mutation(id, uint64(i), Operation{Kind: "create", Path: "/" + id, Data: bytes.Repeat([]byte(id), 256)})
				if res := request(s, mutations, body); res.Code != 200 {
					b.Fatal(res.Code)
				}
			}
			b.StopTimer()
			if err := s.VerifyStable(context.Background(), uint64(b.N)); err != nil {
				b.Fatal(err)
			}
		})
	}
}
