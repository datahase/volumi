package nfs3

import (
	"cmp"
	"context"
	"path"
	"slices"
	"sync"
	"time"

	"volumi.local/server/drive"
)

// A program that lists a folder with details asks about each file, one after
// the other. Each question is a round trip, and during an upload each waits for
// the bytes ahead of it. So from the second file on, the next files of the folder
// come with one question, at one revision, and answer what follows.
//
// Such an answer serves once per file and kind of question, for scanAge at most,
// and only while no change of ours touched the file or its folder. A change by
// another device can therefore show up to scanAge late, but only on the first
// question about that file after a scan. macOS itself keeps attributes longer.
const (
	scanAge     = 2 * time.Second
	scanFolders = 16
	scanNames   = 10000 // remembered per folder
)

type scans struct {
	mu      sync.Mutex
	folders map[uint64]*scan
}

type scan struct {
	touched time.Time
	last    uint64 // file asked about one by one, at touched
	order   []scanName
	since   look      // changes after this count against the answers
	asked   time.Time // before the server was
	parent  drive.Entry
	ready   map[uint64]*scanEntry
}
type scanName struct {
	id   uint64
	name string
}
type scanEntry struct {
	entry drive.Entry
	used  uint32 // bit per procedure
}

// folder is called with the lock held.
func (s *scans) folder(id uint64) *scan {
	f := s.folders[id]
	if f == nil {
		if s.folders == nil {
			s.folders = map[uint64]*scan{}
		}
		if len(s.folders) >= scanFolders {
			var oldest uint64
			for k, v := range s.folders {
				if o := s.folders[oldest]; o == nil || v.touched.Before(o.touched) {
					oldest = k
				}
			}
			delete(s.folders, oldest)
		}
		f = &scan{}
		s.folders[id] = f
	}
	return f
}

func (f *scan) fill(since look, asked time.Time, parent drive.Entry, list []drive.Entry) {
	f.since, f.asked, f.parent, f.ready = since, asked, parent, make(map[uint64]*scanEntry, len(list))
	for _, e := range list {
		f.ready[e.Inode] = &scanEntry{entry: e}
	}
}

// listed keeps what a complete listing said, in the order macOS will ask.
func (s *scans) listed(k *look, asked time.Time, parent drive.Entry, list []drive.Entry) {
	if len(list) > scanNames {
		return
	}
	order := make([]scanName, len(list))
	for i, e := range list {
		order[i] = scanName{e.Inode, path.Base(e.Path)}
	}
	slices.SortFunc(order, func(a, b scanName) int { return cmp.Compare(a.id, b.id) })
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.folder(parent.Inode)
	f.touched, f.order = asked, order
	f.fill(*k, asked, parent, list)
}

// scanned answers a question about one file of a folder. A file is known by its
// number or its name. It returns nil if the question must go to the server.
func (b *DriveBackend) scanned(ctx context.Context, k *look, proc uint32, dir string, dirID, id uint64, name string) (child, parent *drive.Entry) {
	s, now := &b.scans, time.Now()
	take := func(f *scan) bool {
		e := f.ready[id]
		if e == nil || e.used&(1<<proc) != 0 || time.Since(f.asked) > scanAge || path.Base(e.entry.Path) != name || path.Dir(e.entry.Path) != dir {
			return false
		}
		since := f.since
		since.ids = []uint64{id, dirID}
		b.names.Lock()
		defer b.names.Unlock()
		if !b.unchanged(&since) {
			return false
		}
		e.used |= 1 << proc
		got, folder := e.entry, f.parent
		child, parent = &got, &folder
		return true
	}
	s.mu.Lock()
	f := s.folder(dirID)
	at := slices.IndexFunc(f.order, func(n scanName) bool { return n.name == name })
	if at < 0 {
		s.mu.Unlock()
		return nil, nil
	}
	if id == 0 {
		id = f.order[at].id
	}
	if take(f) {
		s.mu.Unlock()
		return child, parent
	}
	alone := f.last == id || now.Sub(f.touched) > scanAge
	f.touched, f.last = now, id
	next := f.order[at:min(len(f.order), at+drive.MaxListNames)]
	s.mu.Unlock()
	if alone || len(next) < 2 {
		return nil, nil
	}
	since := new(look)
	if !b.beginLook(since) {
		return nil, nil
	}
	names := make([]string, len(next))
	for i, n := range next {
		names[i] = n.name
	}
	folder, err := b.client.Client.Inspect(ctx, dir, dirID, "")
	if err != nil || folder.Entry == nil {
		return nil, nil // the plain question reports what is wrong
	}
	list, err := b.client.Client.ListNames(ctx, dir, folder.Revision, names)
	if err != nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f.fill(*since, now, *folder.Entry, list)
	take(f)
	return child, parent
}
