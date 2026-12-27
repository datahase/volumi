package bridge

import (
	"bytes"
	"container/list"
	"encoding/hex"
	"io"
	"sync"
	"sync/atomic"

	"volumi.local/server/drive"
)

// CacheStats counts clean payload bytes in memory, excluding allocator and
// bounded index overhead. HTTP counters count application body bytes consumed,
// including errors, excluding URLs, headers, compression and transport framing.
type CacheStats struct {
	// Elapsed times include failed attempts. Idle staging overlaps POST, so
	// timings are not additive. Directory syncs exclude initial parent setup.
	JournalFileSyncs, JournalFileSyncUS, JournalDirSyncs, JournalDirSyncUS, JournalDirReused uint64
	JournalChecks, JournalChecksUS, JournalStages, JournalWaitUS, JournalReused              uint64
	JournalPending, JournalIdle, JournalReceipt, JournalConflict                             uint64
	CleanBytes, PeakBytes, HighBytes, LowBytes, LastTrimBytes                                int
	Entries                                                                                  int
	Hits, Misses, Evictions                                                                  uint64
	Requests, RequestBodyBytes, ResponseBodyBytes                                            uint64
}

type countedBody struct {
	io.ReadCloser
	total *atomic.Uint64
}

func (b countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.total.Add(uint64(n))
	return n, err
}

type cleanKey struct {
	inode, version uint64
	digest         [32]byte
	size, offset   int64
	length         int
}

func keyFor(item drive.Entry, offset int64, length int) (cleanKey, bool) {
	k := cleanKey{inode: item.Inode, version: item.Version, size: item.Size, offset: offset, length: length}
	if item.Kind != "file" || item.Inode < 2 || item.Version == 0 || length == 0 || len(item.Hash) != 64 {
		return k, false
	}
	_, err := hex.Decode(k.digest[:], []byte(item.Hash))
	return k, err == nil
}

type cleanRange struct {
	key  cleanKey
	data []byte
}

// Admit verified GET ranges and, under an exclusive hold, small complete
// content verified against the acknowledged post-image digest. The LRU
// owns its bytes and never shares dirty buffers or ranges across clients.
type cleanCache struct {
	mu                       sync.Mutex
	lru                      list.List
	index                    map[cleanKey]*list.Element
	stats                    CacheStats
	requests, sent, received atomic.Uint64
}

const (
	highBytes   = 16 << 20
	lowBytes    = 12 << 20
	highEntries = 4096
	lowEntries  = 3072
)

func (c *Client) CacheStats() CacheStats {
	q := &c.cache
	q.mu.Lock()
	defer q.mu.Unlock()
	s := q.stats
	m := &c.metrics
	s.JournalFileSyncs, s.JournalFileSyncUS = m.files.Load(), m.fileNS.Load()/1000
	s.JournalDirSyncs, s.JournalDirSyncUS = m.dirs.Load(), m.dirNS.Load()/1000
	s.JournalDirReused = m.dirReused.Load()
	s.JournalChecks, s.JournalChecksUS = m.checks.Load(), m.checkNS.Load()/1000
	s.JournalStages, s.JournalWaitUS, s.JournalReused = m.stages.Load(), m.waitNS.Load()/1000, m.reused.Load()
	s.JournalPending, s.JournalIdle, s.JournalReceipt, s.JournalConflict = m.pending.Load(), m.idle.Load(), m.receipt.Load(), m.conflict.Load()
	s.HighBytes, s.LowBytes = highBytes, lowBytes
	s.Entries = len(q.index)
	s.Requests, s.RequestBodyBytes, s.ResponseBodyBytes = q.requests.Load(), q.sent.Load(), q.received.Load()
	return s
}

func (q *cleanCache) lookup(k cleanKey) []byte {
	q.mu.Lock()
	defer q.mu.Unlock()
	if e := q.index[k]; e != nil {
		q.lru.MoveToFront(e)
		return e.Value.(cleanRange).data // immutable, never exposed to caller
	}
	q.stats.Misses++
	return nil
}

func (q *cleanCache) hit(data []byte) []byte {
	q.mu.Lock()
	q.stats.Hits++
	q.mu.Unlock()
	return bytes.Clone(data)
}

func (q *cleanCache) put(k cleanKey, data []byte) {
	if len(data) == 0 || len(data) > lowBytes {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.index == nil {
		q.index = make(map[cleanKey]*list.Element)
	}
	if q.index[k] != nil {
		return
	}
	if q.stats.CleanBytes+len(data) > highBytes || len(q.index) >= highEntries {
		for q.stats.CleanBytes+len(data) > lowBytes || len(q.index) >= lowEntries {
			e := q.lru.Back()
			old := q.lru.Remove(e).(cleanRange)
			delete(q.index, old.key)
			q.stats.CleanBytes -= len(old.data)
			q.stats.Evictions++
		}
		q.stats.LastTrimBytes = q.stats.CleanBytes + len(data)
	}
	owned := make([]byte, len(data))
	copy(owned, data)
	q.index[k] = q.lru.PushFront(cleanRange{k, owned})
	q.stats.CleanBytes += len(data)
	q.stats.PeakBytes = max(q.stats.PeakBytes, q.stats.CleanBytes)
}
