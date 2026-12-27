//go:build !darwin

package main

import (
	"os"
	"strings"
)

func bootID() (string, error) {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(raw)), err
}

func mountSources() ([]string, error) {
	raw, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		source, _, _ := strings.Cut(line, " ")
		out = append(out, strings.ReplaceAll(source, `\040`, " "))
	}
	return out, nil
}
