// volumi-bridge exposes one synthetic workspace to a local WebDAV client.
// The printed URL is a temporary bearer capability. Never log or share it.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"volumi.local/server/bridge"
)

// The pinned path consumes exactly two lines from a closed inherited pipe.
// An absent or invalid leaf must never fall back to the standard transport.
func bridgeClient(endpoint, workspace string, pinned bool, input io.Reader) (*bridge.Client, error) {
	if !pinned {
		line, err := bufio.NewReader(io.LimitReader(input, 4096)).ReadString('\n')
		if err != nil && err != io.EOF {
			return nil, errors.New("could not read token")
		}
		return bridge.New(endpoint, workspace, strings.TrimSpace(line))
	}
	invalid := errors.New("invalid private pilot setup")
	if !bridge.TestTailnetEndpoint(endpoint) || !strings.HasSuffix(endpoint, ":47831") || len(workspace) != 32 {
		return nil, invalid
	}
	if _, err := hex.DecodeString(workspace); err != nil {
		return nil, invalid
	}
	const limit = 8192 + 1 + 64 + 1
	raw, err := io.ReadAll(io.LimitReader(input, limit+1))
	if err != nil || len(raw) > limit {
		return nil, invalid
	}
	encoded, second, ok := strings.Cut(string(raw), "\n")
	token, terminated := strings.CutSuffix(second, "\n")
	if !ok || !terminated || len(token) != 64 {
		return nil, invalid
	}
	if _, err := hex.DecodeString(token); err != nil {
		return nil, invalid
	}
	leaf, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || base64.StdEncoding.EncodeToString(leaf) != encoded {
		return nil, invalid
	}
	return bridge.NewTestTailnet(endpoint, workspace, token, leaf)
}

func run() error {
	pinned := flag.Bool("test-tailnet-tls", false, "require a public leaf in standard base64 PEM before the token on stdin")
	parent := flag.Int("parent-pid", 0, "stop if the launching parent exits")
	server := flag.String("server", "", "Volumi loopback or private TLS server URL")
	journal := flag.String("journal", "", "private workspace-specific journal directory")
	status := flag.Bool("status", false, "inspect the published journal without contacting the server")
	retry := flag.Bool("retry-pending", false, "resend the identical pending mutation only when its receipt is absent and revision still matches")
	workspace := flag.String("workspace", "", "workspace ID")
	listen := flag.String("listen", "127.0.0.1:0", "loopback listener")
	flag.Parse()
	if *parent != 0 && (*parent <= 1 || os.Getppid() != *parent) {
		return errors.New("bridge parent mismatch")
	}
	if *journal == "" || *workspace == "" {
		return errors.New("--journal and --workspace are required")
	}
	if *status {
		state, id, err := bridge.PendingID(*journal, *workspace)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(struct {
			State string `json:"state"`
			ID    string `json:"id,omitempty"`
		}{state, id})
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil || host != "127.0.0.1" {
		return errors.New("only 127.0.0.1 is allowed")
	}
	client, err := bridgeClient(*server, *workspace, *pinned, os.Stdin)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *parent != 0 {
		go func() {
			ticker := time.NewTicker(500 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if os.Getppid() != *parent {
						stop()
						return
					}
				}
			}
		}()
	}
	defer client.Close()
	if err := client.Open(ctx, *journal, *retry); err != nil {
		return err
	}
	if _, err := client.Revision(ctx); err != nil {
		return errors.New("server authorization failed")
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	prefix := "/" + hex.EncodeToString(random[:])
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	control := hex.EncodeToString(random[:])
	listener, err := net.Listen("tcp4", *listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	addr := listener.Addr().String()
	srv := &http.Server{
		Handler:           newHandler(addr, prefix, control, client),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 32 << 10,
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]string{"url": "http://" + addr + prefix + "/", "control": control}); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(listener) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
