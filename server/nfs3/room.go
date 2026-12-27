package nfs3

import (
	"context"
	"time"
)

// roomCheck refuses new files shortly before a strict drive is full. That
// reaches the program from open, while macOS holds none of its data. A refusal
// of a WRITE comes after write has returned, see refusals. The server still
// decides on every change, so a wrong estimate costs no data.
type roomCheck struct {
	on, known bool
	full      bool  // by the server's own answer, not by the estimate
	left      int64 // for new files
	at        time.Time
}

// EnableRoomCheck is for drives that send each change to the server at once.
// Local-first drives count for themselves.
func (b *DriveBackend) EnableRoomCheck() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.room.on = true
}

// roomLeft is an estimate for a few seconds. It asks again before it says no,
// at most once a second. Servers from before the answer leave it unknown.
func (b *DriveBackend) roomLeft(ctx context.Context) (int64, bool) {
	r := &b.room
	if !r.on || b.client.Away() {
		return 0, false
	}
	if age := time.Since(r.at); age > 5*time.Second || r.known && r.left <= 0 && (!r.full || age > time.Second) {
		left, known, err := b.client.Room(ctx)
		r.left, r.known, r.at = left, known && err == nil, time.Now()
		r.full = left <= 0
	}
	return r.left, r.known
}

// spend counts a change with more than it usually costs.
func (r *roomCheck) spend(changes, bytes int) {
	r.left -= int64(changes)*64<<10 + 2*int64(bytes)
}

// result learns from the server's answer to a change.
func (r *roomCheck) result(code uint32, proc uint32, bytes int) {
	switch {
	case code == 28 && proc == 2: // too long for what is left, which a new file may still fit
	case code == 28:
		if !r.full { // else the next count must not move further away
			r.full, r.left, r.at = true, 0, time.Now()
		}
	case code != 0:
	case proc == 2 || proc == 12: // may have made room
		if r.left <= 0 {
			r.at = time.Time{}
		}
	default:
		r.spend(1, bytes)
	}
}
