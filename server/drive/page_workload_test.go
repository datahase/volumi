package drive

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// Each iteration includes HTTP handler dispatch, publication and file/directory
// Sync for a create and 2,048 mode changes. Initialization, recovery and exact
// replay checks are outside the timer. Metadata counts logical catalog and page
// bytes published, excluding the data blob and filesystem overhead.
func BenchmarkReceiptPublication(b *testing.B) {
	const count = 2049
	payload := []byte("same synthetic file\n")
	bodies := make([][]byte, count)
	for i := range bodies {
		op := Operation{Kind: "chmod", Path: "/fixture", Mode: 0600 + uint32(i%2)}
		if i == 0 {
			op.Kind = "create"
			op.Data = payload
		}
		bodies[i] = mutation(fmt.Sprintf("%032d", i), uint64(i), op)
	}
	for _, paged := range []bool{false, true} {
		b.Run(fmt.Sprintf("paged=%t", paged), func(b *testing.B) {
			b.StopTimer()
			open := Open
			if paged {
				open = CreatePaged
			}
			var catalogBytes, pageBytes int64
			for trial := 0; trial < b.N; trial++ {
				parent := b.TempDir()
				if base := os.Getenv("VOLUMI_KEEP_BENCH"); base != "" {
					dir, err := os.MkdirTemp(base, "publication-")
					if err != nil {
						b.Fatal(err)
					}
					parent = dir
					b.Logf("retained %s", dir)
				}
				root := filepath.Join(parent, "store")
				s, err := open(root, fixtureQuota)
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { s.Close() })
				receipts := make([]Receipt, count)
				b.StartTimer()
				for i, body := range bodies {
					w := request(s, mutations, body)
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &receipts[i]) != nil || receipts[i].Revision != uint64(i+1) {
						b.Fatalf("publication %d: %d %s", i, w.Code, w.Body)
					}
					catalogBytes += s.catalogSize
				}
				b.StopTimer()
				for _, p := range s.state.Pages {
					pageBytes += p.Size
				}
				if paged && len(s.state.Pages) != 2 {
					b.Fatal("missing pages")
				}
				if err := s.Close(); err != nil {
					b.Fatal(err)
				}
				r, err := OpenExisting(root, fixtureQuota)
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { r.Close() })
				for i, body := range bodies {
					w := request(r, mutations, body)
					var got Receipt
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got != receipts[i] {
						b.Fatalf("replay %d: %d %s", i, w.Code, w.Body)
					}
				}
				e := r.state.Live.Nodes[r.state.Live.Paths["/fixture"]]
				w := request(r, fmt.Sprintf("/v1/read?path=/fixture&inode=%d&version=%d&offset=0&length=%d", e.Inode, e.Version, len(payload)+1), nil)
				var got Range
				if r.Status().Revision != count || e.Mode != 0600 || e.Size != int64(len(payload)) || w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || !got.EOF || got.Hash != digest(payload) || !bytes.Equal(got.Data, payload) {
					b.Fatal("file state changed after reopen and replay")
				}
				if err := r.Close(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(catalogBytes)/float64(b.N), "catalog-B")
			b.ReportMetric(float64(pageBytes)/float64(b.N), "page-B")
			b.ReportMetric(float64(catalogBytes+pageBytes)/float64(b.N), "metadata-B")
			b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(count*b.N), "us/publication")
		})
	}
}
