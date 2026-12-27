package main

import (
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Homebrew deletes the folder of the old version. A service has to use a link
// that moves on with an upgrade, but only when it leads to this program. A
// service from the time when the package was called volumi-server keeps working.
func TestPathsAfterUpgrade(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keg := filepath.Join(root, "Cellar", "volumi", "0.1.0")
	exe := filepath.Join(keg, "bin", "volumi")
	opt := func(formula, name string) string { return filepath.Join(root, "opt", formula, "bin", name) }
	check := func(want ...string) {
		t.Helper()
		if got := programs(exe); !slices.Equal(got, append(want, exe)) {
			t.Fatal(got)
		}
	}
	link := func(to, from string) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(from), 0700), os.Symlink(to, from)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.MkdirAll(filepath.Dir(exe), 0700), os.WriteFile(exe, nil, 0700)); err != nil {
		t.Fatal(err)
	}
	link("volumi", filepath.Join(keg, "bin", "volumi-server"))
	check()
	link(keg, filepath.Join(root, "opt", "volumi"))
	check(opt("volumi", "volumi"), opt("volumi", "volumi-server"))
	link(keg, filepath.Join(root, "opt", "volumi-server"))
	all := []string{opt("volumi", "volumi"), opt("volumi", "volumi-server"), opt("volumi-server", "volumi"), opt("volumi-server", "volumi-server")}
	check(all...)
	if other := "/srv/a/.local/share/volumi-server/x/volumi-server"; !slices.Equal(programs(other), []string{other}) {
		t.Fatal(programs(other))
	}

	f := serviceFiles{Home: root}
	if got := f.adopt(programs(exe)).Binary; got != all[0] {
		t.Fatal("no unit yet", got)
	}
	unit := func(binary string) {
		t.Helper()
		body, err := serviceFiles{root, binary}.render()
		if err := errors.Join(err, os.MkdirAll(filepath.Dir(f.unit()), 0700), os.WriteFile(f.unit(), body, 0600)); err != nil {
			t.Fatal(err)
		}
	}
	unit(all[3])
	if got := f.adopt(programs(exe)).Binary; got != all[3] {
		t.Fatal("old unit", got)
	}
	unit("/srv/other/volumi")
	if got := f.adopt(programs(exe)); got.Binary != all[0] {
		t.Fatal("another program", got.Binary)
	}
}

func TestPairingHasItsOwnSlots(t *testing.T) {
	g := &gateway{active: make(chan struct{}, 1), pairs: make(chan struct{}, 1)}
	status := func(method, route string) int {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(method, route, strings.NewReader("")))
		return w.Code
	}
	g.pairs <- struct{}{}
	if a, b := status("POST", "/v1/pair"), status("GET", "/v1/status"); a != 503 || b != 401 {
		t.Fatal(a, b)
	}
	<-g.pairs
	g.active <- struct{}{}
	if a, b := status("POST", "/v1/pair"), status("GET", "/v1/status"); a != 400 || b != 503 {
		t.Fatal(a, b)
	}
}
