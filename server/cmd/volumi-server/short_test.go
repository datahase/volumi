package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestShortFormat(t *testing.T) {
	if len(shortAlphabet) != 32 {
		t.Fatal("alphabet no longer encodes 5 independent bits")
	}
	for _, ch := range shortAlphabet {
		if strings.Count(shortAlphabet, string(ch)) != 1 {
			t.Fatal("non-unique alphabet")
		}
	}
	for _, s := range []string{"abc-234", "ABC 234", "ABC234", "aBC234", "9Z9-Z9Z"} {
		if !validShortCode(s) {
			t.Errorf("valid input rejected %q", s)
		}
	}
	for _, s := range []string{"aBc-23", "ABC-2345", "ABC  234", "abc234 ", "AB-C234", "ABCI23", "OBC234", "AB0123", "AB\n234", "ABC-23é", "ＡBC234", "ABſ23"} {
		if validShortCode(s) {
			t.Errorf("invalid input accepted %q", s)
		}
	}
}

func TestShortSingleUse(t *testing.T) {
	root, initial := newFixture(t)
	code, err := createShortCode(root)
	if err != nil || len(code) != 7 || code[3] != '-' || !validShortCode(code) || strings.ToUpper(code) != code {
		t.Fatal("short issue failed", err)
	}
	c, err := readConfig(root)
	if err != nil || !shortActive(c) || matches(c.CodeHash, code) || matches(c.CodeHash, strings.ReplaceAll(code, "-", "")) {
		t.Fatal("unexpected challenge state", err)
	}
	if _, err = exchange(root, strings.Repeat("a", 32)); !errors.Is(err, errDenied) {
		t.Fatal("legacy bypass", err)
	}
	type result struct {
		auth map[string]string
		err  error
	}
	results := make(chan result, 16)
	for i := range cap(results) {
		candidate := strings.ToLower(code)
		if i%2 == 0 {
			candidate = strings.ReplaceAll(candidate, "-", "")
		}
		go func() { auth, err := exchange(root, candidate); results <- result{auth, err} }()
	}
	var winner map[string]string
	for range cap(results) {
		r := <-results
		if r.err == nil {
			if winner != nil {
				t.Error("multiple winners")
			}
			winner = r.auth
		} else if !errors.Is(r.err, errDenied) || r.auth != nil {
			t.Error("unexpected concurrent response", r.err)
		}
	}
	c, err = readConfig(root)
	if err != nil || len(c.Devices) != 1 || len(c.ShortAttempts) != 1 || c.Short != nil || c.CodeHash != "" || c.Expires != 0 ||
		winner["workspace"] != initial.Workspace || !validHex(winner["device"], 32) || !validHex(winner["token"], 64) || !matches(c.Devices[winner["device"]], winner["token"]) {
		t.Fatal("incorrect pairing result", err)
	}
	if _, err = exchange(root, code); !errors.Is(err, errDenied) {
		t.Fatal("replay", err)
	}
}

func otherShort(code string) string {
	if code[0] == 'A' {
		return "B" + code[1:]
	}
	return "A" + code[1:]
}

func TestShortRestart(t *testing.T) {
	const env = "VOLUMI_SHORT_FIXTURE"
	if root := os.Getenv(env); root != "" {
		// Read only in a fresh process. No challenge bytes in argv or env.
		c, err := readConfig(root)
		if err != nil || c.Short == nil || c.Short.Tries != 1 || len(c.ShortAttempts) != 1 || c.Short.NextMS != c.ShortAttempts[0]+1000 {
			t.Fatal("lost attempt on reopen", err)
		}
		return
	}
	root, _ := newFixture(t)
	now := time.Unix(1700000000, 0)
	clock := func() time.Time { return now }
	code, err := issueShort(root, clock)
	if err != nil {
		t.Fatal(err)
	}
	deny := func(v string) {
		t.Helper()
		if auth, err := exchangeWithClock(root, v, clock); !errors.Is(err, errDenied) || auth != nil {
			t.Fatal("expected rejection", err)
		}
	}
	deny(otherShort(code))
	cmd := exec.Command(os.Args[0], "-test.run=^TestShortRestart$")
	cmd.Env = append(os.Environ(), env+"="+root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	now = now.Add(999 * time.Millisecond)
	deny(code)
	now = now.Add(time.Millisecond)
	deny(otherShort(code))
	now = now.Add(1999 * time.Millisecond)
	deny(code)
	now = now.Add(time.Millisecond)
	deny(otherShort(code))
	now = now.Add(8 * time.Second)
	deny(code)
	c, err := readConfig(root)
	if err != nil || len(c.Devices) != 0 || len(c.ShortAttempts) != 3 || c.CodeHash != "" || c.Short != nil || c.Expires != 0 {
		t.Fatal("expected exhausted code", err)
	}
	code, err = issueShort(root, clock)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(120 * time.Second)
	deny(code)
}

func TestShortHourlyBudgetAndLegacy(t *testing.T) {
	root, _ := newFixture(t)
	now := time.Unix(1700000000, 0)
	clock := func() time.Time { return now }
	for i := range 10 {
		code, err := issueShort(root, clock)
		if err != nil {
			t.Fatal(i, err)
		}
		if i == 9 {
			if _, err = exchangeWithClock(root, code, clock); err != nil {
				t.Fatal("final valid attempt", err)
			}
		} else if _, err = exchangeWithClock(root, otherShort(code), clock); !errors.Is(err, errDenied) {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
	}
	long, err := createCode(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = exchange(root, long); err != nil {
		t.Fatal(err)
	}
	now = time.Unix(1700003599, 0)
	if code, err := issueShort(root, clock); err == nil || code != "" {
		t.Fatal("hourly limit reset")
	}
	now = now.Add(time.Second)
	code, err := issueShort(root, clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = exchangeWithClock(root, code, clock); err != nil {
		t.Fatal(err)
	}
	c, err := readConfig(root)
	if err != nil || len(c.ShortAttempts) != 10 || len(c.Devices) != 3 {
		t.Fatal("bad rolling window", err)
	}
}

func TestShortKeyProtection(t *testing.T) {
	root, _ := newFixture(t)
	code, err := createShortCode(root)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "pairing.key")
	info, err := os.Lstat(path)
	if err != nil || info.Size() != 32 || info.Mode().Perm() != 0600 {
		t.Fatal("key protection", err)
	}
	if err = os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if auth, err := exchange(root, code); err == nil || auth != nil {
		t.Fatal("missing key accepted")
	}
	if err = os.Symlink(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	if auth, err := exchange(root, code); err == nil || auth != nil {
		t.Fatal("linked key accepted")
	}
	if _, err = createShortCode(root); err == nil {
		t.Fatal("reissued against unsafe key")
	}
}

func TestShortDamagedBudget(t *testing.T) {
	for _, scenario := range []string{"clear", "time", "count", "seal", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			root, _ := newFixture(t)
			now := time.Unix(1700000000, 0)
			clock := func() time.Time { return now }
			code, err := issueShort(root, clock)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = exchangeWithClock(root, otherShort(code), clock); !errors.Is(err, errDenied) {
				t.Fatal(err)
			}
			now = now.Add(2 * time.Second)
			if err = updateAuth(root, func(c *config) error {
				switch scenario {
				case "clear":
					c.ShortAttempts = nil
					c.Short.Tries = 0
					c.Short.NextMS = 0
				case "time":
					c.ShortAttempts[0]--
				case "count":
					c.Short.Tries = 0
					c.Short.NextMS = 0
				case "seal":
					c.ShortSeal = ""
				case "missing":
					c.Short = nil
					c.ShortAttempts = nil
					c.ShortSeal = ""
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err = exchangeWithClock(root, code, clock); err == nil {
				t.Fatal("accepted with damaged state")
			}
			if newCode, err := issueShort(root, clock); err == nil || newCode != "" {
				t.Fatal("reset damaged state")
			}
		})
	}
}
