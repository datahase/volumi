package bridge

import (
	"os"
	"path/filepath"
	"testing"

	"volumi.local/server/drive"
)

// A crash can tear the last record. The rest must survive, and the next one
// must not follow garbage.
func TestIdentitiesTornTail(t *testing.T) {
	name := filepath.Join(privatePath(t), "file-ids")
	os.MkdirAll(filepath.Dir(name), 0700)
	open := func(fresh bool) (*identities, error) { return openIdentities(name, fresh) }
	ids, err := open(true)
	if err != nil {
		t.Fatal(err)
	}
	if err := ids.add([]identity{{5, 16}, {6, 17}, {5, 16}}); err != nil {
		t.Fatal(err)
	}
	if ids.add([]identity{{5, 99}}) == nil {
		t.Fatal("one file, two identities")
	}
	ids.close()
	raw, _ := os.ReadFile(name)
	torn := append(raw, identity{7, 18}.encode()...)
	torn[len(torn)-1] ^= 1
	os.WriteFile(name, append(torn, 1, 2, 3), 0600)
	if ids, err = open(false); err != nil || ids.lookup(5) != 16 || ids.lookup(6) != 17 || ids.lookup(7) != byInode|7 {
		t.Fatal(err, ids)
	}
	if err := ids.add([]identity{{7, 18}}); err != nil {
		t.Fatal(err)
	}
	ids.close()
	if ids, err = open(false); err != nil || ids.lookup(7) != 18 || ids.lookup(5) != 16 {
		t.Fatal(err, ids)
	}
	ids.close()
	if _, err = open(true); err == nil {
		t.Fatal("a new journal inherited identities")
	}
}

// births must number creations exactly as the live set does.
func TestBirths(t *testing.T) {
	mode := uint32(0600)
	op := func(kind, p, to string) drive.Operation {
		return drive.Operation{Kind: kind, Path: p, To: to, SetMode: &mode}
	}
	got := births([]drive.Mutation{
		{ExpectedRevision: 0, Ops: []drive.Operation{op("mkdir", "/d", "")}},
		{ExpectedRevision: 1, Ops: []drive.Operation{op("create", "/d/a", ""), op("setattr", "/x", ""), op("create", "/d/b", "")}},
		{ExpectedRevision: 2, Ops: []drive.Operation{op("link", "/d/a", "/d/l")}},
		{ExpectedRevision: 3, Ops: []drive.Operation{op("rename", "/d", "/e")}},
		{ExpectedRevision: 4, Ops: []drive.Operation{op("rename", "/e/a", "/e/b")}},
		{ExpectedRevision: 5, Ops: []drive.Operation{op("create", "/gone", "")}},
		{ExpectedRevision: 6, Ops: []drive.Operation{op("unlink", "/gone", "")}},
	})
	want := map[string]uint64{"/e": 16, "/e/b": 32, "/e/l": 32}
	if len(got) != len(want) {
		t.Fatal(got)
	}
	for p, id := range want {
		if got[p] != id {
			t.Fatal(p, got)
		}
	}
}
