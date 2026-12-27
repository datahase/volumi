//go:build !darwin

package writequeue

import "os"

func barrier(f *os.File) error { return f.Sync() }
