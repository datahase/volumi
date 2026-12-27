package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

func TestTailnetInput(t *testing.T) {
	for _, s := range []string{"https://100.64.0.1:1", "https://100.127.255.254:65535"} {
		if !endpointForMode(s, true) || endpointForMode(s, false) {
			t.Fatal(s)
		}
	}
	for _, s := range []string{"https://100.63.255.255:443", "https://100.128.0.0:443", "https://100.84.9.3:0", "https://100.84.9.3:0443", "http://100.84.9.3:443", "https://100.84.9.3:443/", "https://100.84.9.3:443?", "https://10.0.0.1:443", "https://example.test:443", "https://u@100.84.9.3:443", "http://127.0.0.1:9443"} {
		if endpointForMode(s, true) {
			t.Fatal(s)
		}
	}
	token := strings.Repeat("f", 64)
	ctx := context.Background()
	leaf := strings.Repeat("a", 6144)
	line := base64.StdEncoding.EncodeToString([]byte(leaf))
	pipe := func(s string) *bufio.Reader { return bufio.NewReaderSize(strings.NewReader(s), 8193) }
	for _, suffix := range []string{"", "\n", "\r\n"} {
		if got, err := readToken(ctx, pipe(token+suffix)); err != nil || got != token {
			t.Fatal("legacy token framing")
		}
	}
	in := pipe(line + "\n" + token + "\ncache-stats\n")
	if got, err := readLeaf(ctx, in); err != nil || string(got) != leaf {
		t.Fatal(err)
	}
	if got, err := readToken(ctx, in); err != nil || got != token {
		t.Fatal(err)
	}
	if got, err := in.ReadString('\n'); err != nil || got != "cache-stats\n" {
		t.Fatal("overread", got, err)
	}
	for _, bad := range []string{"", "\n", "AB==\n", "QQ==\r\n", "QQ==", line + "AAAA\n", "?\n"} {
		if _, err := readLeaf(ctx, pipe(bad)); err == nil {
			t.Fatal("accepted malformed line")
		}
	}
}
