package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"volumi.local/server/drive"
)

// newCopyRoot refuses everything that exists, and folders inside a drive.
func newCopyRoot(to string) (string, error) {
	if to == "" {
		return "", commandError("add --to and a new folder for the copy")
	}
	to, err := filepath.Abs(to)
	if err != nil {
		return "", err
	}
	if err := guidedRoot(to); err != nil {
		return "", err
	}
	for dir := filepath.Dir(to); dir != "/"; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, "server.json")); err == nil {
			return "", errors.New("choose a folder outside of any Volumi drive")
		}
	}
	return to, nil
}

// backup makes a second, complete drive from a stopped one. Going back is the
// same step with the copy as the source, so the backup itself stays as it is.
//
// The copy is a new drive with its own identity and no paired Mac. Under the
// old identity a Mac could take an older state for the one that it knows, since
// revisions are used again. It also keeps credentials out of backups.
func backup(c config, s *drive.Store, to string) error {
	before := s.Status()
	free, err := diskFree(filepath.Dir(to))
	if err != nil {
		return err
	}
	if need := uint64(before.Used + drive.SpareRoom(c.Quota)); free < need {
		return fmt.Errorf("%s needed on that disk, %s is free", humanBytes(need), humanBytes(free))
	}
	err = initializeFormat(to, c.Quota, func(dst string, _ int64) (*drive.Store, error) { return s.CopyTo(dst) })
	if err != nil {
		if _, statErr := os.Lstat(to); statErr == nil {
			err = fmt.Errorf("the copy in %q is incomplete and cannot be used. The source is unchanged. Use another new folder: %w", to, err)
		}
		return err
	}
	made, err := readConfig(to)
	if err != nil {
		return err
	}
	if c.HoldHash != "" {
		fmt.Fprintln(os.Stderr, "volumi: a Mac still has this drive reserved. Changes that it has not sent are not in the copy")
	}
	if guidedTTY(os.Stdout) {
		fmt.Printf("Copied and checked %s at revision %d.\nThe copy in %q is a separate drive without a paired Mac.\n", humanBytes(uint64(before.Used)), before.Revision, to)
		return nil
	}
	return output(map[string]any{"path": to, "workspace": made.Workspace, "revision": before.Revision, "used": before.Used, "quota": c.Quota})
}
