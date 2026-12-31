package automation

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestPrivateInbox(t *testing.T) {
	s := supervisor{root: t.TempDir(), member: "blog-writer", repo: "example/blog"}
	t.Setenv("HOME", s.root)
	if err := os.WriteFile(filepath.Join(s.root, "roster.tsv"), []byte("member\tapp\nblog-writer\texample-app\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.deliver("C1", "2.1", "1.0", "U3"); err != nil {
			t.Fatal(err)
		}
	}
	inbox := filepath.Join(s.root, "inbox")
	entries, err := os.ReadDir(inbox)
	if err != nil || len(entries) != 1 || entries[0].Name() != "slack-C1-2.1.json" {
		t.Fatalf("%v %v", entries, err)
	}
	info, err := entries[0].Info()
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("insecure receipt permissions")
	}
	gh := filepath.Join(s.root, "gh")
	t.Setenv("PATH", s.root+":"+os.Getenv("PATH"))
	if err := os.WriteFile(gh, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if !s.scan(context.Background()) {
		t.Fatal("healthy scan was not recorded")
	}
	snapshot := filepath.Join(inbox, "github.json")
	if err := os.WriteFile(snapshot, []byte("[\"pending\"]"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gh, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if s.scan(context.Background()) {
		t.Fatal("failed PR discovery was reported healthy")
	}
	data, err := os.ReadFile(snapshot)
	if err != nil || !strings.Contains(string(data), "pending") {
		t.Fatal("failed scan discarded pending PRs")
	}
}

func TestSingleReceiver(t *testing.T) {
	s := supervisor{root: t.TempDir()}
	dir, err := os.Open(s.root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if s.serve(ctx, filepath.Join(s.root, "automation.sock"), "test") != 1 || ctx.Err() != nil {
		t.Fatal("started a competing listener")
	}
	if _, err := os.Stat(filepath.Join(s.root, "roster.tsv")); !os.IsNotExist(err) {
		t.Fatal("competing process changed roster")
	}
}

func TestSupervisorHealthAndUpgrade(t *testing.T) {
	// Keep the socket short enough for Darwin's path limit.
	root, err := os.MkdirTemp("/tmp", "olympus-socket-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	t.Setenv("HOME", root)
	t.Setenv("PATH", root)
	s := supervisor{root: root, member: "builder", app: "builder-app", repo: "example/blog", channel: "C1"}
	socket := filepath.Join(root, "automation.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- s.serve(ctx, socket, "v1") }()
	for ctx.Err() == nil && probe(socket, "v1", false) == "stopped" {
		time.Sleep(time.Millisecond)
	}
	if state := probe(socket, "v1", false); state != "slack-and-github" {
		t.Fatalf("missing credentials reported %s", state)
	}
	if state := probe(socket, "v2", false); state != "stale" {
		t.Fatalf("check received %s", state)
	}
	if state := probe(socket, "v2", true); state != "stale" {
		t.Fatalf("upgrade received %s", state)
	}
	if code := <-done; code != 0 || probe(socket, "v1", false) != "stopped" {
		t.Fatal("failed to release old receiver")
	}
}

func TestWakeHintTracksOnlyChannelReferences(t *testing.T) {
	s := supervisor{root: t.TempDir()}
	if err := s.deliver("C1", "101.2", "101.1", "U3"); err != nil {
		t.Fatal(err)
	}
	if waitInbox(t.Context(), s.root, "C1", strings.NewReader(revision(nil))) != 0 {
		t.Fatal("missed delivery during host sleep")
	}
	for _, channel := range []string{"C1", "C2"} {
		files, _ := filepath.Glob(filepath.Join(s.root, "inbox", "slack-"+channel+"-*.json"))
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		code := waitInbox(ctx, s.root, channel, strings.NewReader(revision(files)))
		cancel()
		if code != 3 {
			t.Fatal("spurious wake", code)
		}
	}
}
