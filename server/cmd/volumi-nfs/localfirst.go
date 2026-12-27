package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"time"

	"volumi.local/server/bridge"
	"volumi.local/server/nfs3"
)

// syncStatus keeps the two promises apart. savedOnMac survives this helper.
// Only syncedToServer has a verified server receipt and matching readback.
type syncStatus struct {
	State          string `json:"state"`
	SavedOnMac     uint64 `json:"savedOnMac"`
	SyncedToServer uint64 `json:"syncedToServer"`
	Pending        int    `json:"pending"`
	JournalBytes   int64  `json:"journalBytes"`
	HotBytes       int    `json:"hotBytes"`
	Batches        uint64 `json:"batches"`
	UnsavedBytes   int64  `json:"unsavedBytes"`
}

// statusOf counts what a program wrote and the journal does not have yet. The
// server cannot have it either.
func statusOf(set *bridge.WorkingSet, unsaved int64) syncStatus {
	s := set.Status()
	state := s.State()
	if unsaved > 0 && state == "synced" {
		state = "syncing"
	}
	return syncStatus{state, s.Local, s.Verified, s.Pending, s.JournalBytes, s.HotBytes, s.Batches, unsaved}
}

// keepConnected retries only what time can heal. A blocked set needs a person.
func keepConnected(ctx context.Context, set *bridge.WorkingSet) {
	delay := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if set.Status().Offline == nil {
			delay = time.Second
			continue
		}
		try, done := context.WithTimeout(ctx, 20*time.Second)
		err := set.Reconnect(try)
		done()
		if err != nil {
			delay = min(2*delay, 15*time.Second)
		}
	}
}

// runLocalFirst is the opt-in mode where filesystem durability means this Mac.
// It never releases the writer hold, so pending work keeps its owner.
func runLocalFirst(asked context.Context, cancel context.CancelFunc, c *bridge.Client, journal, volumeName string, moved, recoverOnly, trace bool, parent int, pipe io.Reader, out io.Writer) (runErr error) {
	if !recoverOnly {
		if err := noUnsaved(journal); err != nil {
			return err
		}
	}
	set, err := bridge.OpenClientSet(asked, c, journal, moved)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, set.Close()) }()
	ctx := asked
	if !recoverOnly { // still syncs while it waits for the unmount
		ctx, cancel = context.WithCancel(context.WithoutCancel(asked))
		defer cancel()
	}
	go keepConnected(ctx, set)
	if recoverOnly {
		wait, done := context.WithTimeout(ctx, 40*time.Second)
		defer done()
		if err := recoverUnsaved(wait, set, journal); err != nil && !errors.Is(err, bridge.ErrPending) {
			return err
		}
		for {
			progress := set.Progress()
			s := statusOf(set, 0)
			if s.State == "synced" && noUnsaved(journal) != nil {
				s.State = "syncing"
			}
			if s.State == "synced" || s.State == "blocked" || wait.Err() != nil {
				if err := json.NewEncoder(out).Encode(s); err != nil {
					return err
				}
				if s.State != "synced" {
					return bridge.ErrPending
				}
				return nil
			}
			select {
			case <-progress:
			case <-wait.Done():
			}
		}
	}
	backend, _, err := nfs3.NewWorksetBackend(set)
	if err != nil {
		return err
	}
	defer func() {
		// After every RPC worker has stopped.
		runErr = errors.Join(runErr, backend.Drain(context.Background()))
		body, _ := json.Marshal(statusOf(set, backend.Unsaved()))
		fmt.Fprintf(os.Stderr, "local_first_exit %s\n", body)
	}()
	export, err := newExport(volumeName)
	if err != nil {
		return err
	}
	// Nothing here outlives this helper, so another one must not look the same.
	var verifier [8]byte
	if _, err := rand.Read(verifier[:]); err != nil {
		return err
	}
	rpc, report, err := localRPC(backend, export, verifier, trace, c)
	if err != nil {
		return err
	}
	defer report()
	go rpc.SaveIdle(ctx)
	return serveMount(asked, ctx, cancel, rpc, export, parent, out, func() {
		scan := bufio.NewScanner(pipe)
		scan.Buffer(make([]byte, 128), 128)
		for scan.Scan() && ctx.Err() == nil {
			if scan.Text() != "sync-status" || json.NewEncoder(out).Encode(statusOf(set, backend.Unsaved())) != nil {
				return
			}
		}
	})
}

func newExport(volumeName string) (string, error) {
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	export := "/" + hex.EncodeToString(nonce[:])
	if volumeName != "" {
		export += "/" + volumeName
	}
	return export, nil
}

func localRPC(backend *nfs3.WorksetBackend, export string, verifier [8]byte, trace bool, c *bridge.Client) (*nfs3.RPC, func(), error) {
	service := nfs3.Service{Backend: backend, UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), Stable: true, Verifier: verifier}
	call, report := service.Call, func() {}
	if trace {
		var traced traceStats
		report = func() { traced.report(c) }
		call = func(ctx context.Context, proc uint32, args []byte) []byte {
			start := time.Now()
			reply := service.Call(ctx, proc, args)
			traced.observe(proc, args, reply, time.Since(start))
			return reply
		}
	}
	rpc, err := nfs3.NewRPC(export, service.UID, backend.Root(), call)
	if err != nil {
		return nil, nil, err
	}
	rpc.EnableDarwinSetup()
	rpc.EnableDeferredSync(backend)
	// Resident files and unstable writes are bounded at 192 MiB. Collect
	// harder above this instead of letting request bodies double the heap.
	debug.SetMemoryLimit(384 << 20)
	return rpc, report, nil
}
