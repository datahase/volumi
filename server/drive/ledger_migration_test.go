package drive

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func migrationFiles(t *testing.T, root string) (map[string]string, int64) {
	t.Helper()
	items, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	var total int64
	for _, item := range items {
		b, err := os.ReadFile(filepath.Join(root, item.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[item.Name()] = digest(b)
		total += int64(len(b))
	}
	return files, total
}

func TestCopyToJournalRoundTrip(t *testing.T) {
	for format := 1; format <= 5; format++ {
		t.Run(fmt.Sprint(format), func(t *testing.T) {
			var s *Store
			if format >= 4 {
				s = newPaged(t)
			} else {
				s = fixture(t)
			}
			if format == 1 {
				s.state.Format = 1
			}
			if format == 3 || format == 5 {
				for i := 0; i < baseStride; i += 64 {
					var ops []Operation
					for j := i; j < i+64; j++ {
						ops = append(ops, Operation{Kind: "create", Path: fmt.Sprintf("/f%d", j), Data: []byte("base")})
					}
					check[Receipt](t, s, mutations, mutation(fmt.Sprint(i), s.Status().Revision, ops...))
				}
			}
			before := bytes.Repeat([]byte("x"), blockSize+7)
			after := bytes.Repeat([]byte("y"), blockSize*2+1)
			body := mutation("first", s.Status().Revision, Operation{Kind: "create", Path: "/a", Data: before}, Operation{Kind: "link", Path: "/a", To: "/b"}, Operation{Kind: "symlink", Path: "/s", Target: "a"}, Operation{Kind: "create", Path: "/empty"})
			r := check[Receipt](t, s, mutations, body)
			update := mutation("second", s.Status().Revision, Operation{Kind: "replace", Path: "/b", Data: after}, Operation{Kind: "chmod", Path: "/a", Mode: 0751}, Operation{Kind: "setxattr", Path: "/b", Key: "user.value", Data: []byte{0, 255}})
			last := check[Receipt](t, s, mutations, update)
			s = reopen(t, s)
			if s.state.Format != format {
				t.Fatal(s.state.Format)
			}
			initial, _ := migrationFiles(t, s.root)
			status := s.Status()
			out, err := CopyToJournal(s, filepath.Join(t.TempDir(), "copy"))
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			_, used := migrationFiles(t, out.root)
			want := Status{Revision: status.Revision, Used: used, Quota: status.Quota}
			for trial := 0; trial < 2; trial++ {
				if out.Status() != want || out.ledger == nil || out.state.Format != logFormat || out.state.Next != s.state.Next || !maps.Equal(s.state.Receipts, out.state.Receipts) {
					t.Fatal(out.Status(), want)
				}
				if !reflect.DeepEqual(out.state.Live.Nodes, s.state.Live.Nodes) || !reflect.DeepEqual(out.state.Previous.Nodes, s.state.Previous.Nodes) || !maps.Equal(out.state.Live.Paths, s.state.Live.Paths) || !maps.Equal(out.state.Previous.Paths, s.state.Previous.Paths) {
					t.Fatal("metadata changed")
				}
				exact(t, out, "/a", after)
				exact(t, out, "/b", after)
				exact(t, out, "/empty", nil)
				old := *out.state.Previous
				got, err := out.fileRange(old, old.Nodes[old.Paths["/a"]], 0, int64(len(before)), nil)
				if err != nil || !bytes.Equal(got, before) {
					t.Fatal("predecessor", err)
				}
				if check[Receipt](t, out, mutations, body) != r || check[Receipt](t, out, mutations, update) != last {
					t.Fatal("receipt replay")
				}
				expectFailure(t, out, mutations, mutation("first", 0, Operation{Kind: "create", Path: "/x"}), reused)
				if out.Status() != want {
					t.Fatal("replay mutated destination")
				}
				if trial == 0 {
					out = reopen(t, out)
				}
			}
			check[Receipt](t, out, mutations, mutation("third", status.Revision, Operation{Kind: "replace", Path: "/a", Data: []byte("new")}))
			out = reopen(t, out)
			exact(t, out, "/b", []byte("new"))
			exact(t, s, "/a", after)
			files, _ := migrationFiles(t, s.root)
			if !maps.Equal(initial, files) || s.Status() != status || len(s.state.Receipts) != int(status.Revision) {
				t.Fatal("source changed")
			}
		})
	}
}

func TestCopyToJournalPage(t *testing.T) {
	s := newPaged(t)
	first := mutation("start", 0, Operation{Kind: "create", Path: "/a"})
	r := check[Receipt](t, s, mutations, first)
	for i := uint64(1); i <= pageCount; i++ {
		check[Receipt](t, s, mutations, mutation(fmt.Sprint(i), i, Operation{Kind: "chmod", Path: "/a", Mode: uint32(i%2) + 0600}))
	}
	s = reopen(t, s)
	if len(s.state.Pages) != 1 {
		t.Fatal("no sealed page")
	}
	out, err := CopyToJournal(s, filepath.Join(t.TempDir(), "copy"))
	if err != nil {
		t.Fatal(err)
	}
	out = reopen(t, out)
	if !maps.Equal(s.state.Receipts, out.state.Receipts) || check[Receipt](t, out, mutations, first) != r {
		t.Fatal("lost sealed receipt")
	}
}

func TestCopyToJournalRejectsUnsafeCopy(t *testing.T) {
	for _, which := range []string{"existing", "nested", "alias", "pending", "catalog", "predecessor", "frozen", "closed", "ledger", "quota"} {
		t.Run(which, func(t *testing.T) {
			var s *Store
			var err error
			dir := t.TempDir()
			dst := filepath.Join(dir, "copy")
			src := filepath.Join(dir, "source")
			switch which {
			case "quota":
				s, err = Open(src, 1100)
			case "ledger":
				s, err = CreateJournal(src, fixtureQuota)
			default:
				s, err = Open(src, fixtureQuota)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			switch which {
			case "existing":
				err = os.Mkdir(dst, 0700)
			case "nested":
				dst = filepath.Join(src, "child")
			case "alias":
				err = os.Symlink(src, dst)
				dst = filepath.Join(dst, "child")
			case "pending", "catalog":
				err = os.WriteFile(filepath.Join(src, which), []byte("retain me"), 0600)
			case "predecessor":
				check[Receipt](t, s, mutations, mutation("id", 0, Operation{Kind: "create", Path: "/a", Data: []byte("old")}))
				check[Receipt](t, s, mutations, mutation("id2", 1, Operation{Kind: "replace", Path: "/a", Data: []byte("new")}))
				err = os.WriteFile(filepath.Join(src, digest([]byte("old"))), []byte("bad"), 0600)
			case "frozen":
				s.frozen = true
			case "closed":
				err = s.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			before, _ := migrationFiles(t, src)
			if got, err := CopyToJournal(s, dst); got != nil || err == nil || which == "quota" && !errors.Is(err, full) || which == "existing" && !errors.Is(err, os.ErrExist) {
				t.Fatal(got, err)
			}
			if which == "existing" {
				if items, err := os.ReadDir(dst); err != nil || len(items) != 0 {
					t.Fatal("existing modified")
				}
			} else if which != "quota" {
				if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("unsafe copy created")
				}
			}
			after, _ := migrationFiles(t, src)
			if !maps.Equal(before, after) {
				t.Fatal("source changed")
			}
		})
	}
}
