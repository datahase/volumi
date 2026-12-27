package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"volumi.local/server/drive"
)

const version = "0.1.1"
const defaultQuota = 5 << 30
const maxDevices = 32

type config struct {
	Format    int
	Workspace string
	Quota     int64
	CodeHash  string
	Expires   int64
	Devices   map[string]string
	// Format 2 is mandatory while held. Older gateways must reject this
	// workspace rather than ignore the fence after a process restart.
	HoldHash      string     `json:",omitempty"`
	Short         *shortPair `json:",omitempty"`
	ShortSeal     string     `json:",omitempty"`
	ShortAttempts []int64    `json:",omitempty"`
	// Format 3 is mandatory while removed, for the same reason.
	Removed int64 `json:",omitempty"`
}

var errDenied = errors.New("invalid or expired pairing")
var errUnsafe = errors.New("unsafe or unrecognized Volumi directory")

func quotaBytes(value string) (int64, error) {
	var scale int64 = 1
	for suffix, n := range map[string]int64{"KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30} {
		if strings.HasSuffix(value, suffix) {
			value = strings.TrimSuffix(value, suffix)
			scale = n
			break
		}
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 1 || n > (1<<50)/scale {
		return 0, errors.New("quota must be positive bytes or KiB/MiB/GiB")
	}
	return n * scale, nil
}

func randomID(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func hash(value string) string {
	d := sha256.Sum256([]byte(value))
	return hex.EncodeToString(d[:])
}

func matches(hashValue, value string) bool {
	return subtle.ConstantTimeCompare([]byte(hashValue), []byte(hash(value))) == 1
}

func validHex(value string, size int) bool {
	_, err := hex.DecodeString(value)
	return len(value) == size && err == nil
}

func directory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return errUnsafe
	}
	return nil
}

func privateFile(path string, flags int) (*os.File, error) {
	f, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 ||
		info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, errUnsafe
	}
	return f, nil
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func publish(root, name string, v any) error {
	f, err := os.CreateTemp(root, ".stage-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	err = json.NewEncoder(f).Encode(v)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp, filepath.Join(root, name)); err != nil {
		return err
	}
	return syncDir(root)
}

func readJSON(root, name string, out any) error {
	f, err := privateFile(filepath.Join(root, name), os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil || len(data) > 65536 || json.Unmarshal(data, out) != nil {
		return errUnsafe
	}
	return nil
}

func initialize(root string, quota int64) error {
	return initializeStore(root, quota, false)
}

func initializeStore(root string, quota int64, paged bool) error {
	if paged {
		return initializeFormat(root, quota, drive.CreatePaged)
	}
	return initializeFormat(root, quota, nil)
}

// A create function selects an opt-in format, which never reuses a directory.
func initializeFormat(root string, quota int64, create func(string, int64) (*drive.Store, error)) error {
	if err := os.Mkdir(root, 0700); err != nil {
		if create != nil || !errors.Is(err, os.ErrExist) {
			return err
		}
		c, err := readConfig(root)
		if err != nil {
			return errUnsafe
		}
		if quota != 0 && c.Quota != quota {
			return errors.New("existing quota differs")
		}
		return directory(filepath.Join(root, "store"))
	}
	if quota == 0 {
		quota = defaultQuota
	}
	for _, name := range []string{"owner.lock", "auth.lock"} {
		f, err := privateFile(filepath.Join(root, name), os.O_CREATE|os.O_EXCL|os.O_RDWR)
		if err != nil {
			return err
		}
		if err = f.Close(); err != nil {
			return err
		}
	}
	id, err := randomID(16)
	if err != nil {
		return err
	}
	if create == nil {
		create = drive.Open
	}
	s, err := create(filepath.Join(root, "store"), quota)
	if err != nil {
		return err
	}
	if err = s.Close(); err != nil {
		return err
	}
	if err = publish(root, "server.json", config{Format: 1, Workspace: id, Quota: quota, Devices: map[string]string{}}); err != nil {
		return err
	}
	return syncDir(filepath.Dir(root))
}

// readConfig is for every use of a drive in service.
func readConfig(root string) (config, error) {
	c, err := loadConfig(root)
	if err == nil && c.Removed != 0 {
		err = errRemoved
	}
	return c, err
}

func loadConfig(root string) (config, error) {
	var c config
	if err := directory(root); err != nil {
		return c, err
	}
	if err := readJSON(root, "server.json", &c); err != nil {
		return c, err
	}
	if !(c.Format == 1 && c.HoldHash == "" || c.Format == 2 && validHex(c.HoldHash, 64) || c.Format == 3 && c.HoldHash == "") ||
		(c.Format == 3) != (c.Removed > 0) || c.Removed < 0 ||
		!validHex(c.Workspace, 32) || c.Quota <= 0 || c.Quota > 1<<50 ||
		!validShortState(c) || c.Devices == nil || len(c.Devices) > maxDevices || (c.CodeHash != "" && !validHex(c.CodeHash, 64)) {
		return c, errUnsafe
	}
	for id, digest := range c.Devices {
		if !validHex(id, 32) || !validHex(digest, 64) {
			return c, errUnsafe
		}
	}
	return c, nil
}

func lock(root, name string, flags int) (*os.File, error) {
	f, err := privateFile(filepath.Join(root, name), os.O_RDWR)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), flags); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func updateAuth(root string, edit func(*config) error) error {
	l, err := lock(root, "auth.lock", syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer l.Close()
	c, err := readConfig(root)
	if err != nil {
		return err
	}
	if err = edit(&c); err != nil {
		return err
	}
	return publish(root, "server.json", c)
}

func createCode(root string) (string, error) {
	code, err := randomID(16)
	if err != nil {
		return "", err
	}
	err = updateAuth(root, func(c *config) error {
		if len(c.Devices) >= maxDevices {
			return errors.New("device limit reached")
		}
		if c.Short != nil {
			key, err := shortKey(root, c, false)
			if err != nil {
				return err
			}
			c.Short = nil
			c.ShortSeal = sealShort(c, key)
		}
		c.CodeHash = hash(code)
		c.Expires = time.Now().Add(5 * time.Minute).Unix()
		return nil
	})
	return code, err
}

func exchange(root, code string) (map[string]string, error) {
	return exchangeWithClock(root, code, time.Now)
}

func exchangeWithClock(root, code string, clock func() time.Time) (map[string]string, error) {
	return exchangeBound(root, code, clock, "")
}
func exchangeBound(root, code string, clock func() time.Time, binding string) (map[string]string, error) {
	token, err := randomID(32)
	if err != nil {
		return nil, err
	}
	id, err := randomID(16)
	if err != nil {
		return nil, err
	}
	result := map[string]string{"token": token, "device": id}
	err = updateAuth(root, func(c *config) error {
		now := clock()
		if now.Unix() >= c.Expires || len(c.Devices) >= maxDevices {
			return errDenied
		}
		if c.Short != nil {
			if c.Short.Binding != binding {
				return errDenied
			}
			if err := verifyShort(root, c, code, now); err != nil {
				return err
			}
		} else if !validHex(code, 32) || !matches(c.CodeHash, code) {
			return errDenied
		}
		c.Devices[id] = hash(token)
		c.Short = nil
		c.CodeHash = ""
		c.Expires = 0
		result["workspace"] = c.Workspace
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func revoke(root, id string) error {
	return updateAuth(root, func(c *config) error {
		if _, ok := c.Devices[id]; !ok {
			return fmt.Errorf("device not paired")
		}
		delete(c.Devices, id)
		return nil
	})
}
