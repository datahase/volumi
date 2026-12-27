package drive

import "testing"

func TestCapacitySelector(t *testing.T) {
	s := fixture(t)
	const q = "/v1/inspect?path=/&inode=2"
	type result struct {
		Matched  bool
		Capacity *Status
	}
	if r := check[result](t, s, q, nil); !r.Matched || r.Capacity != nil {
		t.Fatal("ordinary request changed")
	}
	if r := check[result](t, s, q+"&capacity=1", nil); !r.Matched || r.Capacity == nil || *r.Capacity != s.Status() {
		t.Fatal("capacity mismatch")
	}
	if r := check[result](t, s, "/v1/inspect?path=/&inode=12&capacity=1", nil); r.Matched || r.Capacity != nil {
		t.Fatal("stale handle returned capacity")
	}
	for _, extra := range []string{"capacity=0", "capacity=", "capacity=2", "capacity=1&name=a", "capacity=1&capacity=1", "other=1"} {
		expectFailure(t, s, q+"&"+extra, nil, invalid)
	}
}
