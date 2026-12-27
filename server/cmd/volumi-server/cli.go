package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
)

const helpText = `Volumi Server  /  Private storage for your Mac

Get started
  setup                        Create a drive and pair a Mac, step by step
  setup --dry-run              Preview the steps without changing anything

Your drive
  status --data-dir DIR        Storage used, address and paired Macs
  doctor --data-dir DIR        Reopen a stopped drive and check it
  backup --data-dir DIR --to NEW
                               Copy a stopped drive to a new folder and check
                               the copy. To go back, use the backup as DIR
  restore --data-dir DIR       Bring back a drive that was removed in the Mac app
  pair short --data-dir DIR    New code for the Mac, valid for two minutes
  pair revoke DEVICE --data-dir DIR
                               Remove a paired Mac. status lists the devices

Run in the background (Linux, optional)
  service install --data-dir DIR --listen IP:47831 --peer MAC_IP --name NAME
  service start | stop | status | logs | enable | disable | renew | rollback

Other
  version                      Version and SHA-256 of this program
  help all                     Every option, including those for testing

status, doctor and version print JSON when their output is not a terminal.
Add --json to get it in a terminal too.
`

func commandError(format string, args ...any) error {
	return fmt.Errorf(format+". Run %s help to see the commands", append(args, self())...)
}

// explain replaces system errors that do not say what to do next.
func explain(err error, root string) error {
	switch {
	case errors.Is(err, errRemoved):
		return fmt.Errorf("%w. To use it again, run %s restore --data-dir %s", err, self(), guidedQuote(root))
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("no Volumi drive in %q. Check --data-dir, or run %s setup to create a drive", root, self())
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("cannot open %q. Use the account that created the drive: %w", root, err)
	}
	return err
}

func humanBytes(n uint64) string {
	if n < 1<<10 {
		return fmt.Sprintf("%d bytes", n)
	}
	value, unit := float64(n), 0
	for value >= 1023.95 && unit < 5 {
		value /= 1024
		unit++
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", value), ".0") + " " + [...]string{"bytes", "KiB", "MiB", "GiB", "TiB", "PiB"}[unit]
}

func diskFree(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil
}

type report struct {
	Version   string   `json:"version"`
	Workspace string   `json:"workspace"`
	Running   bool     `json:"running"`
	Endpoint  string   `json:"endpoint"`
	Revision  uint64   `json:"revision"`
	Quota     int64    `json:"quota"`
	Used      int64    `json:"used"`
	Available uint64   `json:"available"`
	Devices   []string `json:"devices"`
	Check     string   `json:"check"`
}

func (r report) text(w io.Writer, root string) error {
	state, checked := "Stopped", "drive reopened without errors"
	if r.Running {
		state, checked = "Running", "last figures from the running server"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Volumi Server  /  %s\n\n  Folder    %q\n", state, root)
	if r.Running {
		fmt.Fprintf(&b, "  Address   %s\n", r.Endpoint)
	}
	percent := 0.0
	if r.Quota > 0 {
		percent = 100 * float64(r.Used) / float64(r.Quota)
	}
	fmt.Fprintf(&b, "  Storage   %s of %s used (%.0f%%)\n", humanBytes(uint64(r.Used)), humanBytes(uint64(r.Quota)), percent)
	fmt.Fprintf(&b, "  Disk      %s free\n", humanBytes(r.Available))
	if uint64(max(r.Quota-r.Used, 0)) > r.Available {
		fmt.Fprintln(&b, "            Less than the drive may still use. Free some space on this disk.")
	}
	if len(r.Devices) == 0 {
		fmt.Fprintf(&b, "  Macs      None paired. Run %s pair short --data-dir %s\n", self(), guidedQuote(root))
	}
	for i, id := range r.Devices {
		label := "          "
		if i == 0 {
			label = "Macs      "
		}
		fmt.Fprintf(&b, "  %s%s\n", label, id)
	}
	fmt.Fprintf(&b, "  Check     %s\n", checked)
	_, err := io.WriteString(w, b.String())
	return err
}

// People get text in a terminal. Scripts and the app keep the JSON.
func showReport(r report, root string, asJSON bool) error {
	if asJSON || !guidedTTY(os.Stdout) {
		return output(r)
	}
	return r.text(os.Stdout, root)
}
