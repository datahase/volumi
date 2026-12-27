package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandErrorsSayWhatToDo(t *testing.T) {
	root := filepath.Join(guidedParent(t), "drive")
	for _, tc := range []struct{ args, want string }{
		{"start", `unknown command "start"`},
		{"pair", "choose pair short"},
		{"status", "add --data-dir"},
		{"status --color", "help to see the commands"},
		{"status extra --data-dir " + root, "unexpected argument"},
		{"status --data-dir " + root, "no Volumi drive in"},
		{"doctor --data-dir " + filepath.Join(root, "missing"), "no Volumi drive in"},
	} {
		if err := run(strings.Fields(tc.args)); err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "--test-") {
			t.Fatalf("%s: %v", tc.args, err)
		}
	}
	for _, args := range []string{"help", "help all", "status -h"} {
		if err := run(strings.Fields(args)); err != nil {
			t.Fatal(args, err)
		}
	}
}

func TestReportText(t *testing.T) {
	var out bytes.Buffer
	r := report{Running: true, Endpoint: "https://100.64.0.1:47831", Quota: 5 << 30, Used: 1 << 30, Available: 2 << 30, Devices: []string{"one", "two"}}
	if err := r.text(&out, "/srv/a\x1b[2J"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/  Running", "1 GiB of 5 GiB used (20%)", "2 GiB free", "Free some space", "https://100.64.0.1:47831", "Macs      one\n", "          two\n"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "\x1b") {
		t.Fatal("control character")
	}
	for n, want := range map[uint64]string{0: "0 bytes", 1023: "1023 bytes", 1536: "1.5 KiB", 1<<20 - 1: "1 MiB", 5 << 30: "5 GiB", 1 << 50: "1 PiB"} {
		if got := humanBytes(n); got != want {
			t.Fatalf("%d: %q", n, got)
		}
	}
}
