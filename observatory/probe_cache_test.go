package observatory

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCachedProbeReuseAndReplacement(t *testing.T) {
	dir := t.TempDir()
	cache := newProbeCache()
	defer cache.close()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "timeout"), []byte("#!/bin/sh\nshift 3\nexec \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	install := func(text string) {
		t.Helper()
		path := filepath.Join(dir, "olympus-linux-amd64")
		if err := os.WriteFile(path+".next", []byte("#!/bin/sh\nprintf "+text+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".next", path); err != nil {
			t.Fatal(err)
		}
	}
	install("one")
	a := Agent{Sandbox: "worker", SandboxID: "first"}
	var sockets []string
	var uploads, architectures int
	c := Collection{cache: cache, ProbeDir: dir}
	c.Run = func(ctx context.Context, _, bin string, args []string, input io.Reader, limit int64) ([]byte, error) {
		if bin == "sbx" {
			return json.Marshal([]Box{{Name: a.Sandbox, ID: a.SandboxID, Status: "running"}})
		}
		i := slices.Index(args, "-S")
		if bin != "ssh" || i < 0 || !slices.Contains(args, "-oControlMaster=auto") {
			t.Fatalf("missing multiplexing: %v", args)
		}
		sockets = append(sockets, args[i+1])
		if args[len(args)-1] == "-sm" {
			architectures++
			return []byte("Linux x86_64"), nil
		}
		if input != nil {
			uploads++
		}
		return RunCommand(ctx, "", "sh", []string{"-c", strings.Join(args[i+3:], " ")}, input, limit)
	}
	check := func(want string, count int) {
		t.Helper()
		got, err := c.remote(t.Context(), a, []string{"observe", "1", "git"})
		if err != nil || string(got) != want || uploads != count {
			t.Fatalf("got %q err %v uploads %d", got, err, uploads)
		}
	}
	check("one", 1)
	check("one", 1)
	paths, err := os.ReadDir(filepath.Join(dir, ".cache", "olympus", "probes"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("cache entries %v %v", paths, err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".cache", "olympus", "probes", paths[0].Name()), []byte("corrupt"), 0700); err != nil {
		t.Fatal(err)
	}
	check("one", 2)
	install("two")
	check("two", 3)
	if architectures != 1 {
		t.Fatalf("uname count %d", architectures)
	}
	for _, s := range sockets {
		if s != sockets[0] {
			t.Fatal("socket changed for same target")
		}
	}
	a.SandboxID = "second"
	check("two", 3)
	if architectures != 2 || sockets[len(sockets)-1] == sockets[0] {
		t.Fatal("reused old target state")
	}
}

func TestViewerPolling(t *testing.T) {
	s, err := NewServer(ServerConfig{}, 7778)
	if err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(http.HandlerFunc(s.serveEvents))
	defer h.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := Collection{audience: s, Period: 50 * time.Millisecond, Mapping: filepath.Join(t.TempDir(), "empty.json")}
	if err := os.WriteFile(c.Mapping, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	periods := make(chan int64, 20)
	go c.Collect(ctx, func(snapshot Snapshot) {
		s.Publish(snapshot)
		select {
		case periods <- snapshot.Period:
		case <-ctx.Done():
		}
	})
	expect := func(want int64) {
		t.Helper()
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		for {
			select {
			case p := <-periods:
				if p == want {
					return
				}
			case <-timer.C:
				t.Fatalf("missing period %d", want)
			}
		}
	}
	expect(60000)
	connect := func() io.ReadCloser {
		resp, err := http.Get(h.URL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp.Body
	}
	first := connect()
	defer first.Close()
	expect(50)
	second := connect()
	defer second.Close()
	first.Close()
	expect(50)
	second.Close()
	expect(60000)
	select {
	case <-periods:
		t.Fatal("continued active polling without viewers")
	case <-time.After(150 * time.Millisecond):
	}
	third := connect()
	defer third.Close()
	expect(50)
}
