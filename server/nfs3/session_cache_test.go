package nfs3

import (
	"fmt"
	"reflect"
	"sync"
	"testing"

	"volumi.local/server/drive"
)

func sessionFixture(p string, id uint64) drive.Entry {
	atime := int64(17)
	return drive.Entry{Path: p, Kind: "file", Mode: 0600, Inode: id, Version: 2, Links: 2,
		AccessedNs: &atime, CreateVerifier: []byte("12345678"), Xattrs: map[string][]byte{"user.example": []byte("value")}}
}

func TestSessionCacheOwnership(t *testing.T) {
	var c sessionCache
	e := sessionFixture("/a", 3)
	if c.put(1, 2, e) || c.putNegative(1, 2, "/", 2, "b") || c.begin(0, 2) {
		t.Fatal("zero cache enabled")
	}
	if !c.begin(1, 2) || !c.put(1, 2, e) {
		t.Fatal("admission")
	}
	corrupt := func(got drive.Entry) {
		*got.AccessedNs = 0
		got.CreateVerifier[0] = 0
		got.Xattrs["user.example"][0] = 0
		got.Xattrs["another"] = nil
	}
	corrupt(e)
	for i := 0; i < 2; i++ {
		got, ok := c.get(1, 2, "/a", 3)
		if !ok || !reflect.DeepEqual(got, sessionFixture("/a", 3)) {
			t.Fatal("shared cache payload", got)
		}
		corrupt(got)
	}
	if _, ok := c.get(1, 2, "/a", 4); ok {
		t.Fatal("replaced inode")
	}
	if _, ok := c.get(1, 2, "/b", 3); ok {
		t.Fatal("unseen alias")
	}
	if !c.putNegative(1, 2, "/d", 5, "a") || !c.negative(1, 2, "/d", 5, "a") ||
		c.negative(1, 2, "/d", 6, "a") || c.negative(1, 2, "/e", 5, "a") || c.negative(1, 2, "/d", 5, "b") ||
		c.negative(1, 2, "/d", 5, "./a") || c.negative(1, 2, "/d/", 5, "a") {
		t.Fatal("negative identity")
	}
	if _, ok := c.get(1, 2, "/d/a", 5); ok {
		t.Fatal("negative returned attributes")
	}
	if c.putNegative(1, 2, "/", 2, "../escape") || c.putNegative(1, 2, "/d/..", 5, "bad") {
		t.Fatal("aliased component")
	}
	if c.put(1, 2, sessionFixture("/d/a", 6)) {
		t.Fatal("accepted contradictory record")
	}
	if _, ok := c.get(1, 2, "/a", 3); ok || c.active || c.retained != 0 {
		t.Fatal("contradiction did not fence all names")
	}
}

func TestSessionCacheInvalidation(t *testing.T) {
	var c sessionCache
	if !c.begin(1, 0) || !c.putNegative(1, 0, "/", 2, "name") {
		t.Fatal("empty workspace")
	}
	if c.negative(1, 1, "/", 2, "name") || c.negative(1, 0, "/", 2, "name") {
		t.Fatal("revision drift not fenced")
	}
	if !c.begin(2, 2) {
		t.Fatal("new generation")
	}
	for _, name := range []string{"/a", "/link"} {
		if !c.put(2, 2, sessionFixture(name, 3)) {
			t.Fatal(name)
		}
	}
	if !c.putNegative(2, 2, "/", 2, "dest") {
		t.Fatal("dest")
	}
	c.invalidate() // before a rename or an unresolved request, regardless of outcome
	if c.begin(2, 2) || !c.begin(3, 2) {
		t.Fatal("generation reuse")
	}
	if c.put(2, 2, sessionFixture("/late", 3)) || c.putNegative(2, 2, "/", 2, "dest") {
		t.Fatal("late fill")
	}
	for _, name := range []string{"/a", "/link", "/late"} {
		if _, ok := c.get(3, 2, name, 3); ok {
			t.Fatal(name)
		}
	}
	if c.negative(3, 2, "/", 2, "dest") {
		t.Fatal("negative survived")
	}
	if !c.begin(4, 3) || !c.put(4, 3, sessionFixture("/dest", 3)) {
		t.Fatal("new destination")
	}
	if c.begin(5, 2) || c.begin(5, 3) {
		t.Fatal("rollback/reuse")
	}
}

func TestSessionCacheBounds(t *testing.T) {
	var c sessionCache
	c.begin(1, 2)
	for i := 0; i < sessionCacheEntries; i++ {
		if !c.putNegative(1, 2, "/", 2, fmt.Sprint(i)) {
			t.Fatal(i)
		}
	}
	if !c.negative(1, 2, "/", 2, "0") || !c.put(1, 2, sessionFixture("/extra", 9)) ||
		!c.negative(1, 2, "/", 2, "0") || c.negative(1, 2, "/", 2, "1") || len(c.entries) != sessionCacheEntries {
		t.Fatal("count LRU")
	}
	c.begin(2, 2)
	e := sessionFixture("/huge", 4)
	e.Xattrs["large"] = make([]byte, sessionCacheBytes)
	if c.put(2, 2, e) || c.retained != 0 {
		t.Fatal("oversize admission")
	}
	for i := 0; i < 12; i++ {
		e.Path = fmt.Sprintf("/large%d", i)
		e.Xattrs["large"] = make([]byte, 256<<10)
		if !c.put(2, 2, e) || c.retained > sessionCacheBytes || len(c.entries) > 7 {
			t.Fatal("byte budget", i, c.retained)
		}
	}
	if _, ok := c.get(2, 2, "/large0", 4); ok {
		t.Fatal("oldest not evicted")
	}
	if _, ok := c.get(2, 2, "/large11", 4); !ok {
		t.Fatal("newest lost")
	}
}

func TestSessionCacheLateFillRace(t *testing.T) {
	var c sessionCache
	c.begin(1, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for n := 0; n < 100; n++ {
				c.put(1, 2, sessionFixture("/old", 3))
				c.putNegative(1, 2, "/", 2, "new")
				if hit, ok := c.get(1, 2, "/old", 3); ok {
					hit.CreateVerifier[0] = 0
				}
			}
		}()
	}
	close(start)
	c.invalidate()
	c.begin(2, 2)
	if !c.put(2, 2, sessionFixture("/new", 3)) {
		t.Fatal("fresh fill")
	}
	wg.Wait()
	if _, ok := c.get(2, 2, "/new", 3); !ok || c.negative(2, 2, "/", 2, "new") || len(c.entries) != 1 {
		t.Fatal("stale result")
	}
}
