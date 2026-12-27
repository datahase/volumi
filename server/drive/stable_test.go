package drive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

const stableURL = "/v1/stable?revision="

func TestStableRevisionAndReopen(t *testing.T) {
	s := fixture(t)
	for _, suffix := range []string{"", "-1", "0&revision=0", "0&bogus=1", "18446744073709551616"} {
		expectFailure(t, s, stableURL+suffix, nil, invalid)
	}
	if got := check[stableEvidence](t, s, stableURL+"0", nil); got != (stableEvidence{0, true}) {
		t.Fatal(got)
	}
	check[Receipt](t, s, mutations, mutation("seed", 0, Operation{Kind: "create", Path: "/x", Data: []byte("abc")}, Operation{Kind: "link", Path: "/x", To: "/y"}))
	body := mutation("update", 1, Operation{Kind: "write", Path: "/x", Data: []byte("xyz")})
	ack := check[Receipt](t, s, mutations, body)
	var calls []string
	s.fault = func(stage string) error { calls = append(calls, stage); return nil }
	for _, rev := range []string{"1", "3"} {
		expectFailure(t, s, stableURL+rev, nil, stale)
		if w := request(s, stableURL+rev, nil); w.Code != 409 {
			t.Fatal(w.Code)
		}
	}
	if got := check[stableEvidence](t, s, stableURL+"2", nil); got != (stableEvidence{2, true}) {
		t.Fatal(got)
	}
	if !slices.Equal(calls, []string{"stable-blob", "stable-blob", "stable-catalog", "stable-directory"}) {
		t.Fatal(calls)
	}
	s = reopen(t, s)
	exact(t, s, "/y", []byte("xyz"))
	if check[Receipt](t, s, mutations, body) != ack {
		t.Fatal("replay receipt changed")
	}
	if got := check[stableEvidence](t, s, stableURL+"2", nil); got != (stableEvidence{2, true}) {
		t.Fatal(got)
	}
}

func TestStableFailureFences(t *testing.T) {
	for _, point := range []string{"stable-blob", "stable-catalog", "stable-directory"} {
		t.Run(point, func(t *testing.T) {
			s := fixture(t)
			check[Receipt](t, s, mutations, mutation("seed", 0, Operation{Kind: "create", Path: "/x", Data: []byte("abc")}))
			s.fault = func(stage string) error {
				if stage == point {
					return syscall.EIO
				}
				return nil
			}
			expectFailure(t, s, stableURL+"1", nil, "EIO")
			expectFailure(t, s, stableURL+"1", nil, uncertain)
			expectFailure(t, s, mutations, mutation("other", 1, Operation{Kind: "create", Path: "/other"}), uncertain)
			s = reopen(t, s)
			exact(t, s, "/x", []byte("abc"))
			if got := check[stableEvidence](t, s, stableURL+"1", nil); got != (stableEvidence{1, true}) {
				t.Fatal(got)
			}
		})
	}
}

func TestStableDetectsSameSizeCorruption(t *testing.T) {
	for _, name := range []string{"catalog", digest([]byte("abc"))} {
		t.Run(name, func(t *testing.T) {
			s := fixture(t)
			check[Receipt](t, s, mutations, mutation("seed", 0, Operation{Kind: "create", Path: "/x", Data: []byte("abc")}))
			f, err := os.OpenFile(filepath.Join(s.root, name), os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt([]byte("!"), 0); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			expectFailure(t, s, stableURL+"1", nil, "EIO")
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if recovered, err := OpenExisting(s.root, fixtureQuota); err == nil {
				recovered.Close()
				t.Fatal("corruption accepted")
			}
		})
	}
}

const recoverURL = "/v1/stable?recover=1"

func TestExplicitBarrierRecovery(t *testing.T) {
	for _, point := range []string{"stable-blob", "stable-catalog", "stable-directory"} {
		for _, fault := range []syscall.Errno{syscall.EIO, syscall.ENOSPC} {
			t.Run(point+"/"+fault.Error(), func(t *testing.T) {
				s := fixture(t)
				check[Receipt](t, s, mutations, mutation("seed", 0, Operation{Kind: "create", Path: "/x", Data: []byte("old")}))
				body := mutation("write", 1, Operation{Kind: "write", Path: "/x", Data: []byte("new")})
				ack := check[Receipt](t, s, mutations, body)
				s.fault = func(stage string) error {
					if stage == point {
						return fault
					}
					return nil
				}
				want := problem("EIO")
				if fault == syscall.ENOSPC {
					want = full
				}
				expectFailure(t, s, stableURL+"2", nil, want)
				expectFailure(t, s, recoverURL+"&revision=1", nil, stale)
				expectFailure(t, s, recoverURL+"&extra=1", nil, invalid)
				expectFailure(t, s, recoverURL+"&recover=1", nil, invalid)
				expectFailure(t, s, recoverURL, nil, want)
				expectFailure(t, s, "/v1/status", nil, uncertain)
				expectFailure(t, s, mutations, body, uncertain)
				var calls []string
				s.fault = func(stage string) error { calls = append(calls, stage); return nil }
				if got := check[stableEvidence](t, s, recoverURL, nil); got != (stableEvidence{2, true}) {
					t.Fatal(got)
				}
				if !slices.Equal(calls, []string{"stable-blob", "stable-blob", "stable-catalog", "stable-directory"}) {
					t.Fatal(calls)
				}
				exact(t, s, "/x", []byte("new"))
				if got := check[Receipt](t, s, mutations, body); got != ack {
					t.Fatal(got)
				}
				if got := check[stableEvidence](t, s, recoverURL+"&revision=2", nil); got != (stableEvidence{2, true}) {
					t.Fatal(got)
				}
				if got := check[Receipt](t, s, mutations, mutation("next", 2, Operation{Kind: "create", Path: "/y"})); got.Revision != 3 {
					t.Fatal(got)
				}
			})
		}
	}
}

func TestRecoveryDetectsCorruptionWhileFrozen(t *testing.T) {
	s := fixture(t)
	check[Receipt](t, s, mutations, mutation("seed", 0, Operation{Kind: "create", Path: "/x", Data: []byte("abc")}))
	s.fault = func(string) error { return syscall.EIO }
	expectFailure(t, s, stableURL+"1", nil, "EIO")
	s.fault = nil
	f, err := os.OpenFile(filepath.Join(s.root, digest([]byte("abc"))), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte("!"), 0); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	expectFailure(t, s, recoverURL, nil, "EIO")
	expectFailure(t, s, recoverURL, nil, uncertain)
	expectFailure(t, s, "/v1/status", nil, uncertain)
}

func TestFileCommitScope(t *testing.T) {
	s := fixture(t)
	check[Receipt](t, s, mutations, mutation("seed", 0, Operation{Kind: "create", Path: "/a", Data: []byte("abc")}, Operation{Kind: "create", Path: "/b", Data: []byte("xyz")}))
	var calls []string
	s.fault = func(stage string) error { calls = append(calls, stage); return nil }
	for _, q := range []string{"1&inode=0", "1&inode=2", "1&inode=999", "1&inode=3&recover=1", "1&inode=3&inode=4"} {
		expectFailure(t, s, stableURL+q, nil, invalid)
	}
	expectFailure(t, s, stableURL+"0&inode=3", nil, stale)
	got := check[struct {
		Revision, Inode    uint64
		FileStable, Stable bool
	}](t, s, stableURL+"1&inode=3", nil)
	if got.Revision != 1 || got.Inode != 3 || !got.FileStable || got.Stable || !slices.Equal(calls, []string{"stable-blob", "stable-catalog", "stable-directory"}) {
		t.Fatal(got, calls)
	}
	s.fault = func(stage string) error {
		if stage == "stable-blob" {
			return syscall.EIO
		}
		return nil
	}
	expectFailure(t, s, stableURL+"1&inode=3", nil, "EIO")
	s.fault = nil
	expectFailure(t, s, stableURL+"1&inode=4", nil, uncertain)
	check[stableEvidence](t, s, recoverURL, nil)
	s = reopen(t, s)
	exact(t, s, "/a", []byte("abc"))
	exact(t, s, "/b", []byte("xyz"))
}

func TestParallelSyncPreservesLateFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- parallelSync(ctx, map[string]int64{"a": 1, "b": 1}, func(k string) error {
			entered <- struct{}{}
			<-release
			if k == "a" {
				return syscall.EIO
			}
			return corrupt
		})
	}()
	<-entered
	<-entered
	cancel()
	close(release)
	err := <-done
	if !errors.Is(err, syscall.EIO) || !errors.Is(err, corrupt) || retryableSync(err) {
		t.Fatal(err)
	}
	if !retryableSync(errors.Join(syscall.ENOSPC, syscall.EIO)) || retryableSync(errors.Join(syscall.EIO, os.ErrPermission)) {
		t.Fatal("retry eligibility")
	}
}
