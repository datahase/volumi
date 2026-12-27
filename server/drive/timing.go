package drive

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"
)

// Bounded by the fixed stage labels in publish, install and syncScopeLocked.
// Times are inclusive and can overlap across concurrent Sync workers.
type driveTiming struct {
	mu      sync.Mutex
	metrics map[string]uint64
}

func (t *driveTiming) measure(stage string, bytes int64) func() {
	if t == nil {
		return func() {}
	}
	start := time.Now()
	return func() {
		elapsed := time.Since(start)
		t.mu.Lock()
		t.metrics[stage+"Calls"]++
		t.metrics[stage+"NS"] += uint64(elapsed)
		if bytes > 0 {
			t.metrics[stage+"Bytes"] += uint64(bytes)
		}
		t.mu.Unlock()
	}
}

func (t *driveTiming) report() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	b, _ := json.Marshal(t.metrics)
	fmt.Fprintf(os.Stderr, "drive_summary %s\n", b)
}
