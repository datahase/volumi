package main

import "syscall"

func bootID() (string, error) { return syscall.Sysctl("kern.bootsessionuuid") }

// mountSources lists the kernel's mount table. MNT_NOWAIT never asks a file
// system, so a mount without a server cannot block this.
func mountSources() ([]string, error) {
	const noWait = 2
	n, err := syscall.Getfsstat(nil, noWait)
	if err != nil {
		return nil, err
	}
	table := make([]syscall.Statfs_t, n+16)
	if n, err = syscall.Getfsstat(table, noWait); err != nil {
		return nil, err
	}
	var out []string
	for _, m := range table[:n] {
		var name []byte
		for _, c := range m.Mntfromname {
			if c == 0 {
				break
			}
			name = append(name, byte(c))
		}
		out = append(out, string(name))
	}
	return out, nil
}
