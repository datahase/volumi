package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"volumi.local/server/drive"
)

func files(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(root, func(p string, i os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		var data []byte
		if i.Mode().IsRegular() {
			data, err = os.ReadFile(p)
		}
		out[p] = fmt.Sprintf("%v %x", i.Mode(), sha256.Sum256(data))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func same(a, b map[string]string) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

// usedDrive has a paired and reserved Mac, a pending code and some content.
func usedDrive(t *testing.T) (string, config) {
	t.Helper()
	root := filepath.Join(guidedParent(t), "drive")
	if err := initialize(root, 8<<20); err != nil {
		t.Fatal(err)
	}
	c, err := readConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	g, s := openFixtureGateway(t, root, c)
	token := pairFixture(t, root)["token"]
	for i, ops := range []string{
		`{"kind":"create","path":"/first","mode":384,"data":"Zmlyc3Q="}`,
		`{"kind":"create","path":"/second","mode":420,"data":"` + strings.Repeat("QUJD", 30000) + `"}`,
	} {
		if w := holdRequest(g, token, "", "POST", "/v1/mutations", fmt.Sprintf(`{"id":"m%d","expectedRevision":%d,"ops":[%s]}`, i, i, ops)); w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
	}
	if w := holdRequest(g, token, strings.Repeat("a", 64), "POST", "/v1/hold", ""); w.Code >= 300 {
		t.Fatal("hold", w.Code, w.Body)
	}
	if _, err := createCode(root); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	c, err = readConfig(root)
	if err != nil || len(c.Devices) != 1 || c.HoldHash == "" || c.CodeHash == "" {
		t.Fatal("fixture", c, err)
	}
	return root, c
}

func TestBackupIsANewDrive(t *testing.T) {
	root, c := usedDrive(t)
	before := files(t, root)
	to := filepath.Join(guidedParent(t), "copy")
	if err := run([]string{"backup", "--data-dir", root, "--to", to}); err != nil {
		t.Fatal(err)
	}
	made, err := readConfig(to)
	if err != nil || made.Workspace == c.Workspace || made.Quota != c.Quota || made.Format != 1 ||
		len(made.Devices) != 0 || made.CodeHash != "" || made.HoldHash != "" {
		t.Fatal("identity", made, err)
	}
	names, err := os.ReadDir(to)
	if err != nil || len(names) != 4 { // two locks, server.json, store
		t.Fatal(names, err)
	}
	if !same(files(t, root), before) {
		t.Fatal("the source changed")
	}
}

func TestBackupRefusesBadPlaces(t *testing.T) {
	root, _ := usedDrive(t)
	other, _ := usedDrive(t)
	dir := guidedParent(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(filepath.Join(dir, "empty"), 0700))
	must(os.WriteFile(filepath.Join(dir, "file"), []byte("keep"), 0600))
	must(os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(dir, "link")))
	must(os.Symlink(dir, filepath.Join(dir, "around")))
	must(os.Mkdir(filepath.Join(dir, "shared"), 0700))
	must(os.Chmod(filepath.Join(dir, "shared"), 0770))
	before := []map[string]string{files(t, root), files(t, other), files(t, dir)}
	for _, to := range []string{"", root, root + "/copy", root + "/store/copy", other, other + "/copy", other + "/store/copy",
		dir + "/empty", dir + "/file", dir + "/link", dir + "/around/copy", dir + "/shared/copy", dir + "/missing/copy", "/"} {
		if err := run([]string{"backup", "--data-dir", root, "--to", to}); err == nil {
			t.Fatal("accepted", to)
		}
	}
	for _, args := range [][]string{{"doctor", "--data-dir", root, "--to", dir + "/new"}, {"backup", "--to", dir + "/new"}, {"backup", "--data-dir", dir + "/empty", "--to", dir + "/new"}} {
		if run(args) == nil {
			t.Fatal("accepted", args)
		}
	}
	owner, err := lock(root, "owner.lock", syscall.LOCK_EX)
	must(err)
	if err := run([]string{"backup", "--data-dir", root, "--to", dir + "/new"}); err == nil || !strings.Contains(err.Error(), "Stop that server") {
		t.Fatal("running server", err)
	}
	owner.Close()
	for i, at := range []string{root, other, dir} {
		if !same(files(t, at), before[i]) {
			t.Fatal("changed", at)
		}
	}
}

// Every file of a backup is cut short, altered or removed in turn, and both
// version numbers are raised. Going back fails before it creates anything.
func TestDamagedBackupIsRefused(t *testing.T) {
	root, _ := usedDrive(t)
	dir := guidedParent(t)
	good := filepath.Join(dir, "good")
	if err := run([]string{"backup", "--data-dir", root, "--to", good}); err != nil {
		t.Fatal(err)
	}
	damage := map[string]func([]byte) []byte{
		"cut":     func(b []byte) []byte { return b[:len(b)/2] },
		"altered": func(b []byte) []byte { b[len(b)/2] ^= 1; return b },
		"removed": func([]byte) []byte { return nil },
	}
	cases := 0
	attempt := func(name, file string, change func([]byte) []byte) {
		t.Helper()
		cases++
		bad, to := filepath.Join(dir, fmt.Sprint("bad", cases)), filepath.Join(dir, fmt.Sprint("new", cases))
		if err := os.CopyFS(bad, os.DirFS(good)); err != nil {
			t.Fatal(err)
		}
		if err := filepath.Walk(bad, func(p string, i os.FileInfo, err error) error {
			return errors.Join(err, os.Chmod(p, i.Mode().Perm()&0700))
		}); err != nil {
			t.Fatal(err)
		}
		at := filepath.Join(bad, file)
		data, err := os.ReadFile(at)
		if err != nil {
			t.Fatal(err)
		}
		if data = change(bytes.Clone(data)); data == nil {
			err = os.Remove(at)
		} else {
			err = os.WriteFile(at, data, 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		before := files(t, bad)
		if err := run([]string{"backup", "--data-dir", bad, "--to", to}); err == nil {
			t.Fatal("accepted", name, file)
		}
		if _, err := os.Lstat(to); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("left something behind", name, file)
		}
		if !same(files(t, bad), before) {
			t.Fatal("changed the backup", name, file)
		}
	}
	list := []string{"server.json"}
	stored, err := os.ReadDir(filepath.Join(good, "store"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range stored {
		if e.Name() != "owner.lock" {
			list = append(list, filepath.Join("store", e.Name()))
		}
	}
	if len(list) < 5 {
		t.Fatal("too few files", list)
	}
	for _, file := range list {
		for name, change := range damage {
			if file == "server.json" && name == "altered" {
				change = func(b []byte) []byte { return bytes.Replace(b, []byte(`"Quota":8`), []byte(`"Quota":9`), 1) }
			}
			attempt(name, file, change)
		}
	}
	attempt("newer drive", "server.json", func(b []byte) []byte { return bytes.Replace(b, []byte(`"Format":1`), []byte(`"Format":3`), 1) })
	attempt("newer storage", "store/catalog", func(b []byte) []byte {
		var record struct {
			State  json.RawMessage
			SHA256 string
		}
		if err := json.Unmarshal(b, &record); err != nil {
			t.Fatal(err)
		}
		state := bytes.Replace(record.State, []byte(`"Format":2`), []byte(`"Format":99`), 1)
		if bytes.Equal(state, record.State) {
			t.Fatal("format not found")
		}
		record.State, record.SHA256 = state, hash(string(state))
		out, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		return out
	})
}

// Storage that changes after the source was opened must not reach a finished
// copy: content that goes bad, or an older catalog that is valid by itself.
func TestBackupChecksTheCopy(t *testing.T) {
	for _, what := range []string{"content", "catalog"} {
		root, c := usedDrive(t)
		at := filepath.Join(root, "store", "catalog")
		old, err := os.ReadFile(at)
		if err != nil {
			t.Fatal(err)
		}
		s, err := drive.OpenExisting(filepath.Join(root, "store"), c.Quota)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if what == "catalog" {
			g := &gateway{root: root, workspace: c.Workspace, handler: s}
			if err := updateAuth(root, func(c *config) error { c.Format, c.HoldHash = 1, ""; return nil }); err != nil {
				t.Fatal(err)
			}
			if w := holdRequest(g, pairFixture(t, root)["token"], "", "POST", "/v1/mutations", `{"id":"later","expectedRevision":2,"ops":[{"kind":"mkdir","path":"/later","mode":448}]}`); w.Code != 200 {
				t.Fatal(w.Code, w.Body)
			}
		} else {
			stored, err := filepath.Glob(filepath.Join(root, "store", strings.Repeat("?", 64)))
			if err != nil || len(stored) == 0 {
				t.Fatal("no content", err)
			}
			at = stored[0]
			if old, err = os.ReadFile(at); err != nil {
				t.Fatal(err)
			}
			old[0] ^= 1
		}
		if err := os.WriteFile(at, old, 0600); err != nil {
			t.Fatal(err)
		}
		to := filepath.Join(guidedParent(t), "copy")
		if err := backup(c, s, to); err == nil || !strings.Contains(err.Error(), "incomplete") {
			t.Fatal(what, err)
		}
		if _, err := readConfig(to); err == nil {
			t.Fatal("a bad copy looks like a drive")
		}
	}
}
