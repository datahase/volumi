package nfs3

import (
	"sync"
	"time"
)

// macOS can lock up for good after a refused WRITE. It keeps the pages, and the
// next write, read or close of that file pushes them out again. The kernel marks
// pages busy before its NFS client takes the file's data lock. Another program
// that learns the file's smaller size from the server takes that lock first and
// then waits for those pages (nfs_vnop_pageout and nfs_data_update_size in Apple's
// published NFS client). Neither wait can be interrupted.
//
// So the size stays untold until the pushing has been over for a moment. Other
// replies leave out the attributes, which NFSv3 makes optional there. GETATTR
// is postponed, and macOS asks again 5 seconds later.
//
// shortcut: this is timed, because no call says that macOS is done. It makes the
// lock-up less likely and guarantees nothing. No saved data depends on it. Remove
// it when Apple's pageout takes the data lock before it holds the pages, or when
// a transport other than NFS replaces the mount.
type refusals struct {
	mu   sync.Mutex
	last map[string]time.Time // by file handle
}

const refusalQuiet = 2 * time.Second // macOS postpones by 5 or more

var refusalClock = time.Now

// note records the end of a WRITE. After one refusal the others count as well,
// also those that fit, since they are the same pages on their way out.
func (r *refusals) note(handle []byte, refused bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := refusalClock()
	for h, at := range r.last {
		if now.Sub(at) >= refusalQuiet {
			delete(r.last, h)
		}
	}
	if _, known := r.last[string(handle)]; !refused && !known {
		return
	}
	if r.last == nil {
		r.last = map[string]time.Time{}
	}
	r.last[string(handle)] = now
}

func (r *refusals) recent(handle []byte) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	at, known := r.last[string(handle)]
	return known && refusalClock().Sub(at) < refusalQuiet
}
