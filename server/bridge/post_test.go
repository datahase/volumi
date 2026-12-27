package bridge

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"volumi.local/server/drive"
)

func TestPostFallback(t *testing.T) {
	m := drive.Mutation{ID: "one", Ops: []drive.Operation{{Path: "/file", Kind: "create"}}}
	r := drive.Receipt{Revision: 1, ID: "one"}
	e := drive.Entry{Path: "/file", Inode: 3, Kind: "file", Links: 1, Version: 1, Xattrs: map[string][]byte{"key": []byte("v")}}
	raw, err := json.Marshal(e)
	if err != nil || !reflect.DeepEqual(decodePost(raw, m, r), e) {
		t.Fatal("valid post", err)
	}
	for _, change := range [][2]string{
		{`"/file"`, `"/other"`},
		{`"version":1`, `"version":2`},
		{`"mode":0,`, ``},
		{`"mode":0,`, `"mode":0,"mode":0,`},
		{`"mode":0,`, `"future":0,"mode":0,`},
		{`"kind":"file"`, `"kind":"socket"`},
		{`"inode":3`, `"inode":"3"`},
	} {
		bad := bytes.Replace(raw, []byte(change[0]), []byte(change[1]), 1)
		if bytes.Equal(raw, bad) || decodePost(bad, m, r).Inode != 0 {
			t.Errorf("bad post accepted %s", bad)
		}
	}
}
