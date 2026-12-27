package drive

import (
	"fmt"
	"testing"
)

func TestLookupPinnedParent(t *testing.T) {
	s := fixture(t)
	check[Receipt](t, s, mutations, mutation("seed", 0, Operation{Kind: "mkdir", Path: "/src", Mode: 0700}, Operation{Kind: "create", Path: "/src/page", Data: []byte("yes")}))
	dir := check[Entry](t, s, "/v1/stat?path=/src", nil)
	url := fmt.Sprintf("/v1/lookup?path=/src&inode=%d&name=", dir.Inode)
	got := check[Lookup](t, s, url+"page", nil)
	if !got.Found || got.Child == nil || got.Child.Size != 3 || got.Child.Path != "/src/page" || got.Parent.Inode != dir.Inode {
		t.Fatal(got)
	}
	if got := check[Lookup](t, s, url+"missing", nil); got.Found || got.Child != nil {
		t.Fatal(got)
	}
	for _, bad := range []string{"", ".", "..", "a%2Fb", "page&name=p"} {
		expectFailure(t, s, url+bad, nil, invalid)
	}
	check[Receipt](t, s, mutations, mutation("move", 1, Operation{Kind: "rename", Path: "/src", To: "/old"}, Operation{Kind: "mkdir", Path: "/src", Mode: 0700}))
	expectFailure(t, s, url+"page", nil, stale)
}

func TestLookupPermissions(t *testing.T) {
	s := fixture(t)
	check[Receipt](t, s, mutations, mutation("init", 0, Operation{Kind: "mkdir", Path: "/parent", Mode: 0700}, Operation{Kind: "mkdir", Path: "/parent/sub", Mode: 0700}, Operation{Kind: "create", Path: "/file"}))
	file := check[Entry](t, s, "/v1/stat?path=/file", nil)
	expectFailure(t, s, fmt.Sprintf("/v1/lookup?path=/file&inode=%d&name=child", file.Inode), nil, notDir)
	dir := check[Entry](t, s, "/v1/stat?path=/parent/sub", nil)
	check[Receipt](t, s, mutations, mutation("deny", 1, Operation{Kind: "chmod", Path: "/parent", Mode: 0600}))
	for _, id := range []uint64{dir.Inode, dir.Inode + 100} {
		expectFailure(t, s, fmt.Sprintf("/v1/lookup?path=/parent/sub&inode=%d&name=child", id), nil, denied)
	}
}
