package drive

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestBlockAppendGrowth(t *testing.T) {
	for _, format := range []int{1, 2} {
		s := fixture(t)
		s.state.Format = format // fresh synthetic baseline only
		check[Receipt](t, s, mutations, mutation("seed", 0, Operation{Kind: "create", Path: "/data"}))
		start := time.Now()
		var expected []byte
		var catalogBytes int64
		for i := 1; i <= 20; i++ {
			data := bytes.Repeat([]byte{byte(i)}, blockSize)
			body := mutation(fmt.Sprint(i), uint64(i), Operation{Kind: "write", Path: "/data", Offset: int64(len(expected)), Data: data})
			got := check[Receipt](t, s, mutations, body)
			if check[Receipt](t, s, mutations, body) != got {
				t.Fatal("replayed write changed")
			}
			expected = append(expected, data...)
			st, err := os.Stat(filepath.Join(s.root, "catalog"))
			if err != nil {
				t.Fatal(err)
			}
			catalogBytes += st.Size()
		}
		elapsed := time.Since(start)
		files, err := os.ReadDir(s.root)
		if err != nil {
			t.Fatal(err)
		}
		var blobBytes int64
		for _, file := range files {
			if validHash(file.Name()) {
				st, err := file.Info()
				if err != nil {
					t.Fatal(err)
				}
				blobBytes += st.Size()
			}
		}
		t.Logf("format=%d file=%d retainedBlobs=%d quotaUsed=%d cumulativeCatalogBytes=%d elapsed=%s", format, len(expected), blobBytes, s.Status().Used, catalogBytes, elapsed)
		want := int64(len(expected))
		if format == 1 {
			want = 210 * blockSize
		}
		if blobBytes != want {
			t.Fatal("unexpected storage growth", blobBytes, want)
		}
		exact(t, s, "/data", expected)
		check[stableEvidence](t, s, stableURL+"21", nil)
		s = reopen(t, s)
		exact(t, s, "/data", expected)
		if s.state.Format != format {
			t.Fatal("format changed")
		}
	}
}

func TestBlockPatches(t *testing.T) {
	s := fixture(t)
	expected := bytes.Repeat([]byte("ab"), blockSize+3)
	check[Receipt](t, s, mutations, mutation("init", 0, Operation{Kind: "create", Path: "/x", Data: expected}, Operation{Kind: "link", Path: "/x", To: "/y"}))
	for i, op := range []Operation{
		{Kind: "write", Offset: blockSize - 1, Data: []byte("ABC")},
		{Kind: "truncate", Size: blockSize + 1},
		{Kind: "truncate", Size: blockSize},
		{Kind: "write", Offset: 3*blockSize + 17, Data: []byte("sparse")},
		{Kind: "truncate", Size: 0},
		{Kind: "write", Offset: 1, Data: []byte{0, 0, 0}},
	} {
		op.Path = "/y"
		prior := bytes.Clone(expected)
		if op.Kind == "truncate" {
			expected = make([]byte, op.Size)
			copy(expected, prior)
		} else {
			expected = make([]byte, max(len(prior), int(op.Offset)+len(op.Data)))
			copy(expected, prior)
			copy(expected[op.Offset:], op.Data)
		}
		check[Receipt](t, s, mutations, mutation(fmt.Sprint(i), uint64(i+1), op))
		s = reopen(t, s)
		exact(t, s, "/x", expected)
		old := s.state.Previous
		e := old.Nodes[old.Paths["/x"]]
		got, err := s.fileRange(*old, e, 0, e.Size, nil)
		if err != nil || !bytes.Equal(prior, got) {
			t.Fatal("previous tree", i, err)
		}
	}
}

func TestBlockFailures(t *testing.T) {
	for _, stage := range []string{"blob-sync", "blob-rename", "blob-directory", "catalog-sync", "catalog-rename", "catalog-directory"} {
		t.Run(stage, func(t *testing.T) {
			s := fixture(t)
			old := bytes.Repeat([]byte{1}, 2*blockSize)
			check[Receipt](t, s, mutations, mutation("start", 0, Operation{Kind: "create", Path: "/x", Data: old}))
			body := mutation("change", 1, Operation{Kind: "write", Path: "/x", Offset: blockSize - 1, Data: []byte("XY")})
			count := 0
			s.fault = func(point string) error {
				if point == stage {
					count++
					if count == 2 || stage[:4] != "blob" {
						return syscall.ENOSPC
					}
				}
				return nil
			}
			code := full
			if stage == "catalog-directory" || stage == "blob-directory" {
				code = uncertain
			}
			expectFailure(t, s, mutations, body, code)
			s = reopen(t, s)
			next := bytes.Clone(old)
			copy(next[blockSize-1:], "XY")
			if stage == "catalog-directory" {
				exact(t, s, "/x", next)
			} else {
				exact(t, s, "/x", old)
			}
			if check[Receipt](t, s, mutations, body).Revision != 2 {
				t.Fatal("receipt")
			}
			exact(t, s, "/x", next)
		})
	}
}

func TestBlockCorruption(t *testing.T) {
	s := fixture(t)
	check[Receipt](t, s, mutations, mutation("start", 0, Operation{Kind: "create", Path: "/x", Data: bytes.Repeat([]byte{1}, 2*blockSize)}))
	e := stat(t, s, "/x")
	key := s.state.Live.parts(e)[1]
	f, err := os.OpenFile(filepath.Join(s.root, key), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte{3}, 0); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	expectFailure(t, s, fmt.Sprintf("/v1/read?path=/x&inode=%d&version=1&length=1&offset=%d", e.Inode, blockSize), nil, "EIO")
	expectFailure(t, s, mutations, mutation("append", 1, Operation{Kind: "write", Path: "/x", Offset: e.Size, Data: []byte("b")}), "EIO")
	if s.Status().Revision != 1 {
		t.Fatal("acknowledged append over corrupt prefix")
	}
	expectFailure(t, s, stableURL+"1", nil, "EIO")
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if r, err := OpenExisting(s.root, fixtureQuota); err == nil {
		r.Close()
		t.Fatal("corrupt data accepted")
	}
}
