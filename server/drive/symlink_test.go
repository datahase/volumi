package drive

import (
	"strings"
	"testing"
)

func TestConfinedLink(t *testing.T) {
	for _, v := range []struct {
		link, target string
		ok           bool
	}{
		{"/node_modules/.bin/next", "../next/dist/bin/next", true},
		{"/node_modules/next", ".pnpm/next@16/node_modules/next", true},
		{"/node_modules/.pnpm/pkg/node_modules/react", "../../react@19/node_modules/react", true},
		{"/dir/link", "../sibling", true},
		{"/link", "../outside", false},
		{"/a/link", "../../outside", false},
		{"/a/link", "../foo/../bar", false},
		{"/a/link", "..", false},
		{"/a/link", "/abs", false},
		{"/a/link", "./x", false},
		{"/a/link", "..//x", false},
		{"/a/link", "../" + strings.Repeat("a", 256), false},
		{"/a/../link", "../x", false},
	} {
		if ConfinedLink(v.link, v.target) != v.ok {
			t.Fatal(v)
		}
	}
}

func TestRenameConfinement(t *testing.T) {
	s := fixture(t)
	check[Receipt](t, s, mutations, mutation("seed", 0,
		Operation{Kind: "mkdir", Path: "/a"}, Operation{Kind: "mkdir", Path: "/a/d"},
		Operation{Kind: "create", Path: "/a/d/x", Data: []byte("same")},
		Operation{Kind: "symlink", Path: "/a/d/link", Target: "../../x"},
		Operation{Kind: "symlink", Path: "/opaque", Target: "../x"},
		Operation{Kind: "create", Path: "/victim", Data: []byte("victim")}))
	for _, to := range []Operation{
		{Kind: "rename", Path: "/a/d/link", To: "/victim"},
		{Kind: "rename", Path: "/a/d", To: "/moved"},
		{Kind: "rename", Path: "/opaque", To: "/a/new"},
	} {
		expectFailure(t, s, mutations, mutation("reject", 1, to), denied)
		if s.Status().Revision != 1 || stat(t, s, "/a/d/link").Target != "../../x" || stat(t, s, "/opaque").Target != "../x" {
			t.Fatal("changed tree")
		}
		exact(t, s, "/a/d/x", []byte("same"))
		exact(t, s, "/victim", []byte("victim"))
	}
	check[Receipt](t, s, mutations, mutation("allowed", 1, Operation{Kind: "rename", Path: "/a/d", To: "/a/ok"}))
	if stat(t, reopen(t, s), "/a/ok/link").Target != "../../x" {
		t.Fatal("target changed")
	}
}
