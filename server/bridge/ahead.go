package bridge

import (
	"context"
	"maps"
	"path"
	"slices"
	"sync"
	"time"

	"volumi.local/server/drive"
)

// A program that reads one small file mostly wants its neighbours next, and
// each of them alone costs a round trip.
const (
	aheadFile  = drive.MaxListFile
	aheadFirst = 16 // files
	aheadLeast = 4
	aheadMost  = drive.MaxListNames
	aheadShare = 16 << 10              // bytes per file of the window
	aheadTime  = 2 * time.Second       // an upload may be waiting
	aheadLooks = 4 * drive.MaxListPage // names looked at while searching
	aheadReads = 6
)

// ahead sizes the window by how much of the last one was read.
type ahead struct{ size, sent, used int }

type wanted struct {
	n        *localNode
	at, hash string
	want     drive.Entry
	version  uint64
}

// FetchAhead is FetchRange, and for a small file it also brings the ones that
// follow it. They are clean copies within the usual memory bound. Progress
// reports each arrival, so a reader need not wait for the rest.
func (w *WorkingSet) FetchAhead(ctx context.Context, p string, off, count int) error {
	for {
		w.mu.Lock()
		n, change := w.lookup(p), w.changed
		coming := n != nil && n.coming && !w.closed
		w.mu.Unlock()
		if !coming {
			break
		}
		select {
		case <-change:
		case <-ctx.Done():
			return ErrCold
		}
	}
	if w.resident(p, off, count) {
		return nil
	}
	w.network.RLock()
	defer w.network.RUnlock()
	w.mu.Lock()
	files := w.window(p)
	revision := w.remoteRev
	w.mu.Unlock()
	if len(files) == 0 {
		return w.fetchRange(ctx, p, off, count)
	}
	defer func() {
		w.mu.Lock()
		for _, f := range files {
			f.n.coming = false
		}
		w.notify()
		w.mu.Unlock()
	}()
	var all sync.WaitGroup
	var first error
	slots, start := make(chan struct{}, aheadReads), time.Now()
	// request runs one request, or not if a guess comes too late.
	request := func(guess bool, do func() error) bool {
		slots <- struct{}{}
		defer func() { <-slots }()
		if guess && time.Since(start) > aheadTime {
			return false
		}
		if err := do(); err != nil {
			err = w.lost(err)
			if !guess {
				first = err
			}
			return false
		}
		return true
	}
	bring := func(f wanted, e drive.Entry, data []byte, guess bool) {
		parts := [][]byte{data}
		if data == nil { // an older server, or a full page
			if !request(guess, func() (err error) {
				parts, err = w.c.fetchListed(ctx, e, f.want, f.hash, []int{0})
				return err
			}) {
				return
			}
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		var err error
		switch {
		case data != nil && (!unchanged(e, f.want, f.hash) || hashOf(data) != e.Hash):
			err = w.lostLocked(ErrUpstream)
		case guess && !w.spare(len(parts[0])):
			return
		default:
			if err = w.accept(f.n, f.version, []int{0}, parts); err == nil && guess {
				f.n.early = true
				w.ahead.sent++
			}
		}
		f.n.coming = false
		w.notify()
		if !guess {
			first = err
		}
	}
	// The file itself does not wait for the others.
	groups := map[string][]wanted{"": files[:1]}
	for _, f := range files[1:] {
		groups[path.Dir(f.at)] = append(groups[path.Dir(f.at)], f)
	}
	for _, group := range groups {
		all.Add(1)
		go func() {
			defer all.Done()
			guess := group[0].at != p
			var names []string
			for _, f := range group {
				names = append(names, path.Base(f.at))
			}
			found, data := map[string]drive.Entry{}, map[string][]byte{}
			if !request(guess, func() error {
				list, err := w.c.listSome(ctx, path.Dir(group[0].at), revision, names, data)
				for _, e := range list {
					found[e.Path] = e
				}
				return err
			}) {
				return
			}
			for _, f := range group {
				all.Add(1)
				go func() {
					defer all.Done()
					bring(f, found[f.at], data[f.at], guess)
				}()
			}
		}()
	}
	all.Wait()
	return first
}

// spare makes room for a guess only at the cost of clean, settled files.
func (w *WorkingSet) spare(size int) bool {
	if w.hot+size > maxLocalHot {
		w.evict(size, 0, nil)
	}
	return w.hot+size <= maxLocalHot
}

// window picks the file at p and small cold ones after it, and marks them.
func (w *WorkingSet) window(p string) (files []wanted) {
	if w.closed || w.fault != nil || w.offline != nil {
		return nil
	}
	pick := func(n *localNode, at string) bool {
		if n.kind != "" || len(n.chunks) != 1 || n.chunks[0].data != nil || n.size > aheadFile || n.coming || w.pinned(n) > w.verified {
			return false
		}
		files = append(files, wanted{n, at, n.hash, w.entry(n, at), n.version})
		return true
	}
	n := w.lookup(p)
	if n == nil || !pick(n, p) {
		return nil
	}
	switch a := &w.ahead; {
	case a.size == 0:
		a.size = aheadFirst
	case a.sent > 0 && a.used*2 >= a.sent:
		*a = ahead{size: min(2*a.size, aheadMost)}
	case a.sent > 0:
		*a = ahead{size: max(a.size/2, aheadLeast)}
	}
	left, looks := w.ahead.size*aheadShare, aheadLooks
	var walk func(dir *localNode, at, after string) bool
	walk = func(dir *localNode, at, after string) bool {
		if len(dir.kids) > aheadLooks {
			return true // sorting takes long
		}
		for _, name := range slices.Sorted(maps.Keys(dir.kids)) {
			if name <= after {
				continue
			}
			k, full := w.nodes[dir.kids[name]], path.Join(at, name)
			if looks--; looks < 0 || len(files) >= w.ahead.size {
				return false
			}
			if k.kind == "dir" {
				if !walk(k, full, "") {
					return false
				}
			} else if k.size <= left && pick(k, full) {
				left -= k.size
			}
		}
		return true
	}
	for at := p; at != "/"; at = path.Dir(at) {
		if !walk(w.lookup(path.Dir(at)), path.Dir(at), path.Base(at)) {
			break
		}
	}
	for _, f := range files {
		f.n.coming = true
	}
	return files
}
