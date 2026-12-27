package drive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func newPaged(t *testing.T) *Store {
	t.Helper()
	s, err := CreatePaged(filepath.Join(t.TempDir(), "store"), fixtureQuota)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestPageBoundary(t *testing.T) {
	s := newPaged(t)
	original := mutation("first", 0, Operation{Kind: "create", Path: "/file", Data: []byte("exact")})
	first := check[Receipt](t, s, mutations, original)
	for i := uint64(1); i < pageCount-1; i++ {
		check[Receipt](t, s, mutations, mutation(fmt.Sprintf("id%d", i), i, Operation{Kind: "chmod", Path: "/file", Mode: 0600 + uint32(i%2)}))
	}
	s = reopen(t, s)
	end := mutation("end", pageCount-1, Operation{Kind: "rename", Path: "/file", To: "/done"})
	before := s.Status()
	if before.Revision != pageCount-1 {
		t.Fatal(before)
	}
	// Keep sufficient room for a tiny manifest, insufficient for its new page.
	s.used = fixtureQuota - 4096
	expectFailure(t, s, mutations, end, full)
	s.used = before.Used
	for _, step := range []string{"blob-sync", "blob-rename", "blob-directory", "catalog-sync", "catalog-rename", "catalog-directory"} {
		hit := false
		s.fault = func(point string) error {
			if step == point {
				hit = true
				return syscall.ENOSPC
			}
			return nil
		}
		expected := full
		if step == "blob-directory" || step == "catalog-directory" {
			expected = uncertain
		}
		expectFailure(t, s, mutations, end, expected)
		if !hit || len(s.state.Pages) != 0 || len(s.tail) != pageCount-1 || s.Status().Revision != pageCount-1 {
			t.Fatal(step)
		}
		s = reopen(t, s)
		if step != "catalog-directory" {
			exact(t, s, "/file", []byte("exact"))
			expectFailure(t, s, mutations+"/end", nil, missing)
			if len(s.tail) != pageCount-1 {
				t.Fatal(step)
			}
		} else {
			exact(t, s, "/done", []byte("exact"))
			if len(s.state.Pages) != 1 || len(s.tail) != 0 || s.Status().Revision != pageCount {
				t.Fatal(step)
			}
		}
	}
	if got := check[Receipt](t, s, mutations, end); got != (Receipt{pageCount, digest(end), "end"}) {
		t.Fatal(got)
	}
	if got := check[Receipt](t, s, mutations, original); got != first {
		t.Fatal(got)
	}
	expectFailure(t, s, mutations, mutation("first", pageCount, Operation{Kind: "unlink", Path: "/done"}), reused)
	page := s.state.Pages[0]
	if s.catalogSize > 4096 || s.used != s.catalogSize+page.Size+5 {
		t.Fatalf("accounting: %+v %d page=%+v", s.Status(), s.catalogSize, page)
	}
	t.Logf("before=%d sealed=%d manifest=%d", before.Used-5, page.Size, s.catalogSize)
	later := mutation("later", pageCount, Operation{Kind: "replace", Path: "/done", Data: []byte("after")})
	last := check[Receipt](t, s, mutations, later)
	s = reopen(t, s)
	if len(s.tail) != 1 || check[Receipt](t, s, mutations, later) != last || check[Receipt](t, s, mutations, original) != first {
		t.Fatal("tail/replay")
	}
	exact(t, s, "/done", []byte("after"))
	check[stableEvidence](t, s, stableURL+fmt.Sprint(last.Revision), nil)
	s.state.Receipts[first.ID] = Receipt{first.Revision, digest(nil), first.ID}
	if err := s.stableLocked(context.Background()); !errors.Is(err, corrupt) {
		t.Fatal("acknowledged wrong receipt map", err)
	}
	s.state.Receipts[first.ID] = first
	s.fault = func(point string) error {
		if point == "stable-page" {
			return syscall.EIO
		}
		return nil
	}
	expectFailure(t, s, stableURL+fmt.Sprint(last.Revision), nil, "EIO")
	s.fault = nil
	check[stableEvidence](t, s, "/v1/stable?recover=1", nil)
	// Corrupt only this test's private page. Never touch old fixtures.
	f, err := os.OpenFile(filepath.Join(s.root, page.Hash), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("!"), 0); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	expectFailure(t, s, mutations, mutation("new", last.Revision, Operation{Kind: "unlink", Path: "/done"}), "EIO")
	if err = s.syncScopeLocked(context.Background(), stat(t, s, "/done").Inode); !errors.Is(err, corrupt) {
		t.Fatal(err)
	}
	if err = s.stableLocked(context.Background()); !errors.Is(err, corrupt) {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = OpenExisting(s.root, fixtureQuota); !errors.Is(err, corrupt) {
		t.Fatal(err)
	}
}

func TestPagedOverlayReopen(t *testing.T) {
	s := newPaged(t)
	if _, err := CreatePaged(s.root, fixtureQuota); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	for i := 0; i < baseStride; i += 64 {
		var ops []Operation
		for j := i; j < i+64; j++ {
			ops = append(ops, Operation{Kind: "create", Path: fmt.Sprintf("/f%d", j), Data: []byte("seed")})
		}
		check[Receipt](t, s, mutations, mutation(fmt.Sprint(i), s.Status().Revision, ops...))
	}
	if s.state.Format != pagedDelta {
		t.Fatal(s.state.Format)
	}
	body := mutation("update", s.Status().Revision, Operation{Kind: "replace", Path: "/f1", Data: []byte("updated")})
	r := check[Receipt](t, s, mutations, body)
	s = reopen(t, s)
	exact(t, s, "/f1", []byte("updated"))
	if check[Receipt](t, s, mutations, body) != r {
		t.Fatal("replay")
	}
	check[stableEvidence](t, s, stableURL+fmt.Sprint(r.Revision), nil)
}

func TestInvalidPageManifest(t *testing.T) {
	for _, c := range []catalog{
		{Format: 3, Pages: []receiptPage{{}}},
		{Format: pagedFull, Receipts: map[string]Receipt{}, Revision: pageCount},
		{Format: pagedFull, Receipts: map[string]Receipt{}, Revision: 1},
		{Format: pagedDelta, Receipts: map[string]Receipt{}, Revision: pageCount, Pages: []receiptPage{{Hash: digest(nil), Size: maxPage + 1}}},
	} {
		if err := (&Store{state: c}).loadPages(); !errors.Is(err, corrupt) {
			t.Fatal(c, err)
		}
	}
}

// Measures candidate serialization only. Excludes page validation, Sync and
// directory I/O. Compare the same 30,001st receipt and tree in each format.
func BenchmarkReceiptPages(b *testing.B) {
	const count = 30000
	s := &Store{tail: map[string]Receipt{}}
	c := catalog{Revision: count + 1, Format: pagedDelta, Receipts: make(map[string]Receipt, count)}
	var sealed int
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("%032d", 2*i)
		r := Receipt{uint64(i + 1), digest([]byte(id)), id}
		c.Receipts[id] = r
		s.tail[id] = r
		if len(s.tail) == pageCount {
			raw, err := json.Marshal(s.tail)
			if err != nil {
				b.Fatal(err)
			}
			c.Pages = append(c.Pages, receiptPage{digest(raw), int64(len(raw))})
			sealed += len(raw)
			s.tail = map[string]Receipt{}
		}
	}
	r := Receipt{count + 1, digest([]byte("next")), fmt.Sprintf("%032d", count-1)}
	var idx receiptIndex
	if err := idx.rebuild(c.Receipts); err != nil {
		b.Fatal(err)
	}
	for _, paged := range []bool{false, true} {
		b.Run(fmt.Sprintf("paged=%t", paged), func(b *testing.B) {
			var raw []byte
			var err error
			for i := 0; i < b.N; i++ {
				next := c
				if paged {
					next.Receipts, err = s.stagePage(&next, map[string][]byte{}, r)
					if err != nil {
						b.Fatal(err)
					}
					raw, err = encodeCatalog(next)
				} else {
					next.Format = 3
					next.Pages = nil
					m, e := member(r)
					if e != nil {
						b.Fatal(e)
					}
					raw, err = idx.encode(next, count/2, m)
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(raw)), "catalog-B")
			if paged {
				b.ReportMetric(float64(sealed), "sealed-B")
			}
		})
	}
}

// Construct two full pages without publishing 2048 filesystem transactions.
// TestPageBoundary separately executes the real mutation and durability path.
func TestMultipleReceiptPages(t *testing.T) {
	s := newPaged(t)
	c := catalog{Quota: fixtureQuota, Format: pagedFull, Revision: 2*pageCount + 1, Receipts: map[string]Receipt{"tail": {2*pageCount + 1, digest(nil), "tail"}}}
	for part := 0; part < 2; part++ {
		records := make(map[string]Receipt)
		for i := 1; i <= pageCount; i++ {
			rev := uint64(part*pageCount + i)
			id := fmt.Sprintf("%0*d", 16+part*112, rev)
			records[id] = Receipt{rev, digest([]byte(id)), id}
		}
		data, err := json.Marshal(records)
		if err != nil {
			t.Fatal(err)
		}
		h := digest(data)
		if err := s.install(h, data); err != nil {
			t.Fatal(err)
		}
		c.Pages = append(c.Pages, receiptPage{h, int64(len(data))})
	}
	corruptPages := []catalog{c, c, c, c}
	corruptPages[0].Pages = []receiptPage{c.Pages[1], c.Pages[0]}
	corruptPages[1].Pages = []receiptPage{c.Pages[0], c.Pages[0]}
	corruptPages[2].Pages = []receiptPage{c.Pages[0], {digest(nil), 1}}
	duplicate := fmt.Sprintf("%016d", 1)
	corruptPages[3].Receipts = map[string]Receipt{duplicate: {c.Revision, digest(nil), duplicate}}
	for i, broken := range corruptPages {
		broken.Receipts = maps.Clone(broken.Receipts)
		if err := (&Store{root: s.root, state: broken}).loadPages(); !errors.Is(err, corrupt) {
			t.Fatalf("manifest %d accepted: %v", i, err)
		}
	}
	// Publication verifies the owner's held descriptor before any staging.
	// Borrow the fixture's real lock for this one serialized fault injection.
	expanded := Store{root: s.root, state: c, lock: s.lock}
	if err := expanded.loadPages(); err != nil {
		t.Fatal(err)
	}
	if len(expanded.state.Receipts) != int(c.Revision) || len(expanded.tail) != 1 {
		t.Fatal("incomplete index")
	}
	if got, err := expanded.state.verifiedTail(); err != nil || !maps.Equal(got, expanded.tail) {
		t.Fatal(got, err)
	}
	next := expanded.state
	next.Revision++
	// Verify both unequal sizes with a single bounded scratch region before
	// reaching an injected write error. Avoid changing the fixture catalog.
	expanded.fault = func(point string) error {
		if point == "catalog-sync" {
			return syscall.EIO
		}
		return nil
	}
	if err := expanded.publish(next, nil, nil, &Receipt{next.Revision, digest(nil), "next"}); !errors.Is(err, syscall.EIO) || cap(expanded.pageScratch) != maxPage {
		t.Fatal(err)
	}
}
