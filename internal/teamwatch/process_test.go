package teamwatch

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProcessCancellationCleansLockAndChild(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	results := make(chan int, 1)
	go func() {
		_, code := runProcess(ctx, "sh", []string{"-c", `
set -eu
mkdir lock
trap 'rmdir lock' EXIT
trap 'wait "$child" || :; exit 1' TERM
sh -c 'trap "touch child-stopped; exit" TERM; touch ready; while :; do :; done' &
child=$!
wait "$child"
`}, dir, os.Environ())
		results <- code
	}()

	deadline := time.After(2 * shutdownGrace)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
ready:
	for {
		select {
		case code := <-results:
			t.Fatalf("fixture exited before cancellation: %d", code)
		case <-deadline:
			t.Fatal("fixture did not start")
		case <-ticker.C:
			if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
				break ready
			}
		}
	}

	cancel()
	select {
	case code := <-results:
		if code != -1 {
			t.Fatalf("cancelled process returned %d", code)
		}
	case <-time.After(2 * shutdownGrace):
		t.Fatal("fixture did not stop")
	}
	if _, err := os.Stat(filepath.Join(dir, "lock")); !os.IsNotExist(err) {
		t.Fatalf("fixture lock remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "child-stopped")); err != nil {
		t.Fatalf("fixture child missed termination: %v", err)
	}
}

func TestChildOutputCapForNonWriterToSource(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	output := &childOutput{cancel: cancel}
	type readerOnly struct{ io.Reader }
	data := bytes.Repeat([]byte{'a'}, maxChildOutput)
	if n, err := io.Copy(output, readerOnly{strings.NewReader(string(data))}); err != nil || n != maxChildOutput {
		t.Fatalf("at limit: wrote %d bytes, err %v", n, err)
	}
	if n, err := io.Copy(output, readerOnly{strings.NewReader("a")}); err != context.Canceled || n != 0 {
		t.Fatalf("beyond limit: wrote %d bytes, err %v", n, err)
	}
	if ctx.Err() != context.Canceled || output.buffer.Len() != maxChildOutput {
		t.Fatalf("overflow did not cancel: %v, retained %d bytes", ctx.Err(), output.buffer.Len())
	}
}

func TestCancellationDuringHelperCleanup(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("pr-watch.sh requires jq")
	}
	if _, err := exec.LookPath("shasum"); err != nil {
		if _, err := exec.LookPath("sha256sum"); err != nil {
			t.Skip("pr-watch.sh requires shasum or sha256sum")
		}
	}
	dir := t.TempDir()
	helper, err := filepath.Abs("../../kits/team-context/scripts/pr-watch.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, cleanupCommand := range []string{"rm", "rmdir"} {
		t.Run(cleanupCommand, func(t *testing.T) {
			fixture := filepath.Join(dir, cleanupCommand)
			state := filepath.Join(fixture, "software-factory/pr-watch/durable/tester/example/repo")
			if err := os.MkdirAll(state, 0700); err != nil {
				t.Fatal(err)
			}
			const snapshot = "pending\nprw.fixture\nhead aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\nstate OPEN\n"
			delivery := filepath.Join(state, "15.delivery")
			if err := os.WriteFile(delivery, []byte(snapshot), 0600); err != nil {
				t.Fatal(err)
			}
			realCommand, err := exec.LookPath(cleanupCommand)
			if err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\ntouch ready\nsleep 0.3\nexec \"$PR_WATCH_TEST_CLEANUP\" \"$@\"\n"
			if err := os.WriteFile(filepath.Join(fixture, cleanupCommand), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			env := append(os.Environ(), "PATH="+fixture+":"+os.Getenv("PATH"), "XDG_STATE_HOME="+fixture,
				"PR_WATCH_OWNER=tester", "PR_WATCH_TEST_CLEANUP="+realCommand)
			results := make(chan int, 1)
			go func() {
				_, code := runProcess(ctx, "sh", []string{helper, "ack", "example/repo", "15", "prw.fixture"}, fixture, env)
				results <- code
			}()
			deadline := time.After(2 * shutdownGrace)
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
		ready:
			for {
				select {
				case code := <-results:
					t.Fatalf("helper exited before cancellation: %d", code)
				case <-deadline:
					t.Fatal("helper did not reach cleanup")
				case <-ticker.C:
					if _, err := os.Stat(filepath.Join(fixture, "ready")); err == nil {
						break ready
					}
				}
			}
			cancel()
			select {
			case code := <-results:
				if code != -1 {
					t.Fatalf("cancelled helper returned %d", code)
				}
			case <-time.After(2 * shutdownGrace):
				t.Fatal("helper did not stop")
			}
			if _, err := os.Stat(delivery + ".lock"); !os.IsNotExist(err) {
				t.Fatalf("helper lock remains: %v", err)
			}
		})
	}
}
