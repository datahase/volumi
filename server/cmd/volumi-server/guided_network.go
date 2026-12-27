package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
	"unicode"
)

type guidedPeer struct {
	Name string
	IP   netip.Addr
}

type guidedDevice struct {
	HostName, OS    string
	Online, Expired bool
	TailscaleIPs    []netip.Addr
}

var guidedRange = netip.MustParsePrefix("100.64.0.0/10")

func guidedIPv4(device guidedDevice) (netip.Addr, error) {
	var addr netip.Addr
	for _, ip := range device.TailscaleIPs {
		if !ip.Is4() {
			continue
		}
		if addr.IsValid() || !guidedRange.Contains(ip) || ip.String() == "100.100.100.100" {
			return netip.Addr{}, errors.New("unexpected Tailscale IPv4 address")
		}
		addr = ip
	}
	if !addr.IsValid() {
		return addr, errors.New("Tailscale IPv4 unavailable")
	}
	return addr, nil
}

func guidedParse(data []byte) (netip.Addr, []guidedPeer, error) {
	var status struct {
		BackendState string
		Self         guidedDevice
		Peer         map[string]guidedDevice
	}
	var zero netip.Addr
	if json.Unmarshal(data, &status) != nil {
		return zero, nil, errors.New("could not read Tailscale devices")
	}
	if status.BackendState != "Running" || !status.Self.Online || status.Self.Expired {
		return zero, nil, errors.New("connect this computer to Tailscale first")
	}
	ip, err := guidedIPv4(status.Self)
	if err != nil {
		return zero, nil, err
	}
	seen := map[netip.Addr]bool{ip: true}
	var peers []guidedPeer
	for _, p := range status.Peer {
		if !p.Online || p.Expired {
			continue
		}
		remote, err := guidedIPv4(p)
		if err != nil {
			continue
		}
		if seen[remote] {
			return zero, nil, errors.New("duplicate Tailscale address")
		}
		seen[remote] = true
		if !strings.EqualFold(p.OS, "macOS") && !strings.EqualFold(p.OS, "darwin") {
			continue
		}
		name := p.HostName
		if name == "" || len(name) > 63 || strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
			name = "Mac"
		}
		peers = append(peers, guidedPeer{name, remote})
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].IP.Less(peers[j].IP) })
	return ip, peers, nil
}

// Limit captured local status. Device details never go into logs or files.
type guidedOutput struct{ buf bytes.Buffer }

func (out *guidedOutput) Write(p []byte) (int, error) {
	if len(p) > 2<<20-out.buf.Len() {
		return 0, errors.New("device list exceeds 2 MiB")
	}
	return out.buf.Write(p)
}

func guidedNetwork() (netip.Addr, []guidedPeer, error) {
	var executable string
	for _, path := range []string{"/usr/bin/tailscale", "/usr/local/bin/tailscale", "/bin/tailscale", "/Applications/Tailscale.app/Contents/MacOS/Tailscale"} {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			executable = path
			break
		}
	}
	if executable == "" {
		return netip.Addr{}, nil, errors.New("Tailscale CLI not found. Use a computer with Tailscale already connected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "status", "--json")
	cmd.WaitDelay = time.Second
	var out guidedOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return netip.Addr{}, nil, errors.New("Tailscale status unavailable. Check the existing connection")
	}
	return guidedParse(out.buf.Bytes())
}
