package writequeue

import (
	"os"
	"syscall"
)

const barrierFsync = 85 // F_BARRIERFSYNC

// barrier orders this file's bytes before every later write on the drive. It
// is durable only once the final full flush of the same drive succeeds.
func barrier(f *os.File) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), barrierFsync, 0); errno != 0 {
		return f.Sync()
	}
	return nil
}
