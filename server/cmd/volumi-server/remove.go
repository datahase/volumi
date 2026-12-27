package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"syscall"
	"time"
)

var errRemoved = errors.New("this drive was removed from Volumi, its files are still here")

type removal struct {
	Workspace string `json:"workspace"`
	Name      string `json:"name"`
	Revision  uint64 `json:"revision"`
	Held      bool   `json:"held"`
	Removed   bool   `json:"removed"`
}

// removeDrive takes the drive out of service when its paired Mac asks for it.
// No file is deleted, moved or renamed. The only change is one mark in
// server.json, published atomically, so a caller cannot name a path and an
// interrupted request leaves either the old or the new state. "volumi restore"
// takes the mark away. GET shows what would be removed and changes nothing.
//
// The exclusive lock drains admitted writes, as in changeHold. A drive that a
// Mac still has mounted, or that changed since the person looked, is refused.
func (g *gateway) removeDrive(w http.ResponseWriter, r *http.Request, token string) {
	mode := syscall.LOCK_SH
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost:
		mode = syscall.LOCK_EX
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var want struct {
		Workspace string `json:"workspace"`
		Revision  uint64 `json:"revision"`
	}
	if r.URL.RawQuery != "" || len(r.Header.Values(holdHeader)) != 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodPost {
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		d.DisallowUnknownFields()
		if d.Decode(&want) != nil || d.Decode(new(any)) != io.EOF || !validHex(want.Workspace, 32) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	var c config
	l := g.authenticate(w, r, token, mode, &c)
	if l == nil {
		return
	}
	defer l.Close()
	store, ok := g.handler.(interface{ SessionRevision() (uint64, error) })
	if !ok {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	revision, err := store.SessionRevision()
	if err != nil || r.Context().Err() != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodPost {
		switch {
		case want.Workspace != c.Workspace:
			refuse(w, r, http.StatusConflict, "EWORKSPACE")
			return
		case c.Removed != 0:
			// The answer to an earlier request got lost, or its publication
			// reached the rename but not the sync. Publish again, as for a hold.
		case c.HoldHash != "":
			refuse(w, r, http.StatusConflict, "EHELD")
			return
		case want.Revision != revision:
			refuse(w, r, http.StatusConflict, "ESTALE")
			return
		default:
			// A clock before 1970 must not make the mark invalid.
			c.Format, c.Removed = 3, max(time.Now().Unix(), 1)
		}
		if err := publish(g.root, "server.json", c); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}
	reply := removal{Workspace: c.Workspace, Revision: revision, Held: c.HoldHash != "", Removed: c.Removed != 0}
	if g.identity != nil {
		reply.Name = g.identity.name
	}
	_ = json.NewEncoder(w).Encode(reply)
}

// restoreDrive puts a removed drive back in service. Its Macs pair again.
func restoreDrive(root string) error {
	owner, err := lock(root, "owner.lock", syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errors.New("a server still uses this folder. Stop that server first")
	}
	if err != nil {
		return err
	}
	defer owner.Close()
	auth, err := lock(root, "auth.lock", syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer auth.Close()
	c, err := loadConfig(root)
	if err != nil {
		return err
	}
	if c.Removed == 0 {
		return errors.New("this drive was not removed. Nothing to restore")
	}
	c.Format, c.Removed, c.Devices = 1, 0, map[string]string{}
	if err := publish(root, "server.json", c); err != nil {
		return err
	}
	if guidedTTY(os.Stdout) {
		fmt.Println("The drive is back with all its files. Start its server and pair the Mac again.")
		return nil
	}
	return output(map[string]any{"restored": true, "workspace": c.Workspace})
}
