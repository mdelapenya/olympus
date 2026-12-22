package observatory

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

func TestReaderKeyFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "key")
	secret, err := loadReaderKey(file)
	if err != nil || !readerKeyPattern.MatchString(secret) {
		t.Fatal("reader key creation failed")
	}
	reused, err := loadReaderKey(file)
	if err != nil || reused != secret {
		t.Fatal("reader key reuse failed")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if _, err := loadReaderKey(link); err == nil {
		t.Fatal("symlinked key accepted")
	}
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadReaderKey(file); err == nil {
		t.Fatal("group-readable key accepted")
	}
}

func TestVerifyLoginSocket(t *testing.T) {
	server := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7777}
	client := &net.TCPAddr{IP: server.IP, Port: 51000}
	const forward = "n127.0.0.1:7777->127.0.0.1:51000"
	const reverse = "n127.0.0.1:51000->127.0.0.1:7777"

	for _, tc := range []struct {
		name, output string
		want         bool
	}{
		{"server only", forward, false},
		{"exact client", forward + "\n" + reverse, true},
		{"different port", "n127.0.0.1:51001->127.0.0.1:7777", false},
		{"partial match", reverse + "suffix", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := func(ctx context.Context, bin string, args ...string) *exec.Cmd {
				want := []string{"-nP", "-a", "-u", strconv.Itoa(os.Getuid()), "-iTCP:7777", "-sTCP:ESTABLISHED", "-Fn"}
				if bin != "/usr/sbin/lsof" || !slices.Equal(args, want) {
					t.Fatalf("unexpected command %s %v", bin, args)
				}
				return exec.CommandContext(ctx, "/usr/bin/printf", "%s", tc.output)
			}
			if got := verifyLoginSocket(context.Background(), server, client, command); got != tc.want {
				t.Fatalf("got %t, want %t", got, tc.want)
			}
		})
	}
	if verifyLoginSocket(context.Background(), server, client, func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "/nonexistent/observatory-lsof")
	}) {
		t.Fatal("accepted failed socket lookup")
	}
}
