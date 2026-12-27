package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	shortAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	shortTTL      = 120 * time.Second
	shortLimit    = 3
	hourlyLimit   = 10
)

type shortPair struct {
	Tries   int
	NextMS  int64
	Salt    string
	Binding string
}

func normalizeShort(s string) (string, bool) {
	if len(s) == 7 && (s[3] == '-' || s[3] == ' ') {
		s = s[:3] + s[4:]
	}
	if len(s) != 6 {
		return "", false
	}
	var b [6]byte
	for i := range b {
		ch := s[i]
		if ch >= 'a' && ch <= 'z' {
			ch -= 'a' - 'A'
		}
		if strings.IndexByte(shortAlphabet, ch) < 0 {
			return "", false
		}
		b[i] = ch
	}
	return string(b[:]), true
}

func validShortCode(s string) bool { _, ok := normalizeShort(s); return ok }

func validShortState(c config) bool {
	if c.ShortSeal == "" {
		return c.Short == nil && len(c.ShortAttempts) == 0
	}
	if !validHex(c.ShortSeal, 64) || len(c.ShortAttempts) > hourlyLimit {
		return false
	}
	for i, ms := range c.ShortAttempts {
		if ms <= 0 || i > 0 && ms < c.ShortAttempts[i-1] {
			return false
		}
	}
	s := c.Short
	if s == nil {
		return true
	}
	return c.CodeHash != "" && c.Expires > 0 && validHex(s.Salt, 32) && s.Tries >= 0 && s.Tries < shortLimit &&
		s.Tries <= len(c.ShortAttempts) && (s.Tries == 0 && s.NextMS == 0 || s.Tries > 0 && s.NextMS > 0)
}

func shortActive(c config) bool {
	return shortAvailable(c, time.Now())
}

func shortAvailable(c config, now time.Time) bool {
	recent := recentAttempts(c.ShortAttempts, now)
	// A clock that stepped back would record attempts out of order, and that
	// state is refused as damaged from then on.
	if n := len(recent); n > 0 && now.UnixMilli() < recent[n-1] {
		return false
	}
	return c.Short != nil && validShortState(c) && len(c.Devices) < maxDevices &&
		now.Unix() < c.Expires && now.Add(shortTTL).Unix() >= c.Expires &&
		now.UnixMilli() >= c.Short.NextMS && len(recent) < hourlyLimit
}

func recentAttempts(history []int64, now time.Time) []int64 {
	cutoff := now.Add(-time.Hour).UnixMilli()
	for len(history) > 0 && history[0] <= cutoff {
		history = history[1:]
	}
	return history
}

// Only generation may create this key. A copy of server.json alone cannot
// verify guesses. Full access as the server user is outside that boundary.
func shortKey(root string, c *config, create bool) ([]byte, error) {
	path := filepath.Join(root, "pairing.key")
	f, err := privateFile(path, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) && create && c.ShortSeal == "" {
		key := make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return nil, err
		}
		f, err = privateFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		if err != nil {
			return nil, err
		}
		if _, err = f.Write(key); err == nil {
			err = f.Sync()
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
		if err = syncDir(root); err != nil {
			return nil, err
		}
		return key, nil
	}
	if err != nil {
		return nil, err
	}
	key, err := io.ReadAll(io.LimitReader(f, 33))
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	if len(key) != 32 || !hmac.Equal([]byte(c.ShortSeal), []byte(sealShort(c, key))) {
		return nil, errUnsafe
	}
	return key, nil
}

// Authenticate the budget separately from the code digest. The seal
// survives legacy code rotation, device updates and writer hold changes.
// Only the first issuance may start without both a seal and a private key.
// A privileged rollback of both files cannot be detected locally.
func sealShort(c *config, key []byte) string {
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "volumi-short-state-v1:%s:%v", c.Workspace, c.ShortAttempts)
	if s := c.Short; s != nil {
		fmt.Fprintf(mac, ":%s:%d:%d:%s:%d", s.Salt, s.Tries, s.NextMS, c.CodeHash, c.Expires)
		fmt.Fprintf(mac, ":%s", s.Binding)
	}
	return hex.EncodeToString(mac.Sum(nil))
}

func shortMAC(c *config, key []byte, code string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte("volumi-short-v1:" + c.Workspace + ":" + c.Short.Salt + ":" + code))
	return h.Sum(nil)
}

func createShortCode(root string) (string, error) {
	return issueShort(root, time.Now)
}

func issueShort(root string, clock func() time.Time) (string, error) {
	return issueBoundShort(root, clock, "")
}

// A displayed code belongs to the server certificate and the intended peer.
// A different listener reopening this storage cannot redeem the old code.
func pairingBinding(peer, fingerprint string) string {
	return hash("volumi-pair-v1:" + peer + ":" + fingerprint)
}
func issueBoundShort(root string, clock func() time.Time, binding string) (string, error) {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	for i := range raw {
		raw[i] = shortAlphabet[raw[i]&31]
	}
	salt, err := randomID(16)
	if err != nil {
		return "", err
	}
	err = updateAuth(root, func(c *config) error {
		now := clock()
		if len(c.Devices) >= maxDevices {
			return errors.New("device limit reached")
		}
		recent := recentAttempts(c.ShortAttempts, now)
		if n := len(recent); n >= hourlyLimit || n > 0 && now.UnixMilli() < recent[n-1] {
			return errors.New("pairing attempt limit reached, try again later")
		}
		key, err := shortKey(root, c, true)
		if err != nil {
			return err
		}
		c.ShortAttempts = recent
		c.Short = &shortPair{Salt: salt, Binding: binding}
		c.CodeHash = hex.EncodeToString(shortMAC(c, key, string(raw[:])))
		c.Expires = now.Add(shortTTL).Unix()
		c.ShortSeal = sealShort(c, key)
		return nil
	})
	if err != nil {
		return "", err
	}
	return string(raw[:3]) + "-" + string(raw[3:]), nil
}

// Called under auth.lock. Reserve a try durably before evaluating the
// guess. A crash can cost a try, never grant a free comparison. Only the
// subsequent updateAuth publication can create a device and return a token.
func verifyShort(root string, c *config, code string, now time.Time) error {
	normalized, ok := normalizeShort(code)
	if !ok || !shortAvailable(*c, now) {
		return errDenied
	}
	key, err := shortKey(root, c, false)
	if err != nil {
		return err
	}
	expected, err := hex.DecodeString(c.CodeHash)
	if err != nil {
		return errUnsafe
	}
	challenge := *c
	c.ShortAttempts = append(recentAttempts(c.ShortAttempts, now), now.UnixMilli())
	c.Short.Tries++
	if c.Short.Tries >= shortLimit || len(c.ShortAttempts) >= hourlyLimit {
		c.Short, c.CodeHash, c.Expires = nil, "", 0
	} else {
		c.Short.NextMS = now.Add(time.Second << (c.Short.Tries - 1)).UnixMilli()
	}
	c.ShortSeal = sealShort(c, key)
	if err = publish(root, "server.json", c); err != nil {
		return err
	}
	if !hmac.Equal(expected, shortMAC(&challenge, key, normalized)) {
		return errDenied
	}
	c.Short = nil
	c.ShortSeal = sealShort(c, key)
	return nil
}
