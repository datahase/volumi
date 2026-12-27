package drive

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func seedBase(t *testing.T, s *Store) {
	for part := 0; part < baseStride/64; part++ {
		var ops []Operation
		for j := 0; j < 64; j++ {
			ops = append(ops, Operation{Kind: "create", Path: fmt.Sprintf("/f%d", part*64+j), Data: []byte("base")})
		}
		check[Receipt](t, s, mutations, mutation(fmt.Sprint(part), s.Status().Revision, ops...))
	}
	if s.state.Format != 3 || s.base == nil {
		t.Fatal("no baseline")
	}
}

func TestCatalogOverlays(t *testing.T) {
	s := fixture(t)
	seedBase(t, s)
	rev := s.Status().Revision
	body := mutation("overlay", rev, Operation{Kind: "rename", Path: "/f1", To: "/f2"}, Operation{Kind: "unlink", Path: "/f3"}, Operation{Kind: "write", Path: "/f4", Offset: blockSize, Data: []byte("end")}, Operation{Kind: "chmod", Path: "/f7", Mode: 0400})
	receipt := check[Receipt](t, s, mutations, body)
	expanded, _ := encodeCatalog(s.state)
	st, err := os.Stat(filepath.Join(s.root, "catalog"))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("base=%d full=%d overlay=%d", s.baseSize, len(expanded), st.Size())
	if st.Size()*10 >= int64(len(expanded)) {
		t.Fatal("catalog rewrite too large")
	}
	s = reopen(t, s)
	if receipt != check[Receipt](t, s, mutations, body) {
		t.Fatal("receipt replay")
	}
	exact(t, s, "/f2", []byte("base"))
	if stat(t, s, "/f7").Mode != 0400 || s.state.Live.Paths["/f1"] != 0 || s.state.Live.Paths["/f3"] != 0 || s.state.Previous.Paths["/f1"] == 0 || s.state.Previous.Paths["/f3"] == 0 {
		t.Fatal("wrong tree")
	}
	expected := make([]byte, blockSize)
	copy(expected, "base")
	exact(t, s, "/f4", append(expected, "end"...))
	check[stableEvidence](t, s, stableURL+fmt.Sprint(rev+1), nil)
	s.fault = func(stage string) error {
		if stage == "catalog-rename" {
			return syscall.ENOSPC
		}
		return nil
	}
	expectFailure(t, s, mutations, mutation("failed", rev+1, Operation{Kind: "truncate", Path: "/f4", Size: 0}), full)
	s = reopen(t, s)
	exact(t, s, "/f4", append(expected, "end"...))
	f, err := os.OpenFile(filepath.Join(s.root, s.state.Base), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte("!"), 0); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	expectFailure(t, s, mutations, mutation("bad-base", rev+1, Operation{Kind: "mkdir", Path: "/should-not-exist"}), "EIO")
	if s.Status().Revision != rev+1 {
		t.Fatal("published over corrupt base")
	}
	expectFailure(t, s, mutations+"/bad-base", nil, missing)
	expectFailure(t, s, stableURL+fmt.Sprint(rev+1), nil, "EIO")
	s.Close()
	if r, err := OpenExisting(s.root, fixtureQuota); err == nil {
		r.Close()
		t.Fatal("accepted corrupt baseline")
	}
}
