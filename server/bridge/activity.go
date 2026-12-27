package bridge

import (
	"bytes"
	"encoding/json"
	"time"
	"volumi.local/server/drive"
)

type writeActivity struct{ bytes int }

// MountedStats is an observation only. Neither release the journal nor make
// durability decisions based on this sample. No paths or contents leave the helper.
type MountedStats struct {
	Used         int    `json:"used"`
	Limit        int    `json:"limit"`
	Trim         int    `json:"trim"`
	Hits         uint64 `json:"hits"`
	Evictions    uint64 `json:"evictions"`
	State        string `json:"state"`
	RequestBytes int    `json:"requestBytes"`
	ID           string `json:"id,omitempty"`
}

func (c *Client) MountedStats() MountedStats {
	cache := c.CacheStats()
	result := MountedStats{Used: cache.CleanBytes, Limit: cache.HighBytes, Trim: cache.LowBytes, Hits: cache.Hits, Evictions: cache.Evictions, State: "unknown"}
	// A POST may take seconds. Never wait on its lock or confuse this
	// operation with a failed submission waiting for explicit reconciliation.
	if !c.mu.TryLock() {
		if a := c.activeWrite.Load(); a != nil {
			result.State = "sending"
			result.RequestBytes = a.bytes
		}
		return result
	}
	defer c.mu.Unlock()
	j := c.journal
	if j == nil || j.frozen {
		return result
	}
	r, err := readCheckedRecord(j.directory.Name(), c.workspace, j.directory, nil)
	if err != nil || r.State != j.current.State || r.Endpoint != j.current.Endpoint || r.RequireSync != j.current.RequireSync || r.ReceiptSeen != j.current.ReceiptSeen || !bytes.Equal(r.Body, j.current.Body) {
		return result
	}
	switch r.State {
	case "idle":
		result.State = "idle"
	case "conflict", "pending":
		var m drive.Mutation
		if json.Unmarshal(r.Body, &m) == nil && m.ID != "" {
			result.ID = m.ID
			result.State = r.State
			result.RequestBytes = len(r.Body)
		}
	}
	return result
}

// HoldFresh permits a local observation only during the same validation
// interval as CheckHold. It cannot renew the interval or establish ownership.
func (c *Client) HoldFresh() bool {
	return c.Held() && time.Since(holdClock)-time.Duration(c.lastValidated.Load()) < time.Second
}
