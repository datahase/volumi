package drive

import (
	"reflect"
	"testing"
)

func TestPostRevisionAndReplay(t *testing.T) {
	type reply struct {
		Receipt
		Post *Entry
	}
	const route = mutations + "?post=1"
	s := fixture(t)
	body := mutation("first", 0, Operation{Kind: "create", Path: "/a", Data: []byte("old")})
	expectFailure(t, s, mutations+"?post=2", body, invalid)
	expectFailure(t, s, mutations+"?post=1&post=1", body, invalid)
	want := Receipt{1, digest(body), "first"}
	for i := 0; i < 2; i++ {
		got := check[reply](t, s, route, body)
		if got.Receipt != want || got.Post == nil || !reflect.DeepEqual(*got.Post, stat(t, s, "/a")) {
			t.Fatalf("post %d: %+v", i, got)
		}
	}
	for _, got := range []reply{check[reply](t, s, mutations, body), check[reply](t, s, mutations+"/first", nil)} {
		if got.Post != nil || got.Receipt != want {
			t.Fatalf("receipt changed %+v", got)
		}
	}
	expectFailure(t, s, route, append(body, ' '), reused)
	check[Receipt](t, s, mutations, mutation("second", 1, Operation{Kind: "write", Path: "/a", Data: []byte("new")}))
	for i := 0; i < 2; i++ {
		if i == 1 {
			s = reopen(t, s)
		}
		got := check[reply](t, s, route, body)
		if got.Receipt != want || got.Post != nil || s.Status().Revision != 2 {
			t.Fatalf("stale replay %+v", got)
		}
		exact(t, s, "/a", []byte("new"))
	}
}
