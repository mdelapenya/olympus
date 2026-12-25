package observatory

import (
	"bufio"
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
	c := Collection{cache: cache, ProbeDir: dir, ListBoxes: func(context.Context) ([]Box, error) {
		return []Box{{Name: a.Sandbox, ID: a.SandboxID, Status: "running"}}, nil
	}}
	c.Run = func(ctx context.Context, _, bin string, args []string, input io.Reader, limit int64) ([]byte, error) {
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

func TestDigestAfterInPlaceReplacement(t *testing.T) {
	cache := newProbeCache()
	defer cache.close()
	path := filepath.Join(t.TempDir(), "probe")
	stamp := time.Unix(1700000000, 0)
	for _, content := range []string{"first", "other"} {
		if err := os.WriteFile(path, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		stat, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		got, err := cache.digest(f, stat)
		f.Close()
		if err != nil || got != digestString(content) {
			t.Fatalf("unexpected digest for %q: %s (%v)", content, got, err)
		}
	}
}

func TestViewerRefreshRespectsBackoff(t *testing.T) {
	server, err := NewServer(ServerConfig{}, 7778)
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(http.HandlerFunc(server.serveEvents))
	defer web.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	mapping := filepath.Join(t.TempDir(), "agents.json")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(mapping, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"removed":{"host":"/old"},"failing":{"host":"/other"}}`)
	attempts := make(chan struct{}, 5)
	c := Collection{audience: server, Mapping: mapping, Sample: func(_ context.Context, a Agent, _ []Box) (string, ProbeResult, error) {
		if a.Name == "failing" {
			attempts <- struct{}{}
		}
		return "Probe failed", ProbeResult{}, probeFailed
	}}
	idle := make(chan struct{}, 4)
	go c.Collect(ctx, func(s Snapshot) {
		if s.Period == 60000 && len(s.Agents) == 2 {
			s.Events = []Event{{Name: "removed"}}
		}
		server.Publish(s)
		if s.Period == 60000 && len(s.Agents) > 0 && !slices.ContainsFunc(s.Agents, func(v View) bool { return v.Status != "Probe failed" }) {
			select {
			case idle <- struct{}{}:
			case <-ctx.Done():
			}
		}
	})
	waitIdle := func() {
		t.Helper()
		select {
		case <-idle:
		case <-ctx.Done():
			t.Fatal("missing idle snapshot")
		}
	}
	waitIdle()
	<-attempts
	write(`{"failing":{"host":"/other"}}`)
	for i := 0; i < 2; i++ {
		req, err := http.NewRequestWithContext(ctx, "GET", web.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := web.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(resp.Body)
		var first Snapshot
		for scanner.Scan() {
			if line, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
				if err := json.Unmarshal([]byte(line), &first); err != nil {
					t.Fatal(err)
				}
				break
			}
		}
		resp.Body.Close()
		if first.Period != 5000 || len(first.Agents) != 1 || first.Agents[0].Name != "failing" || len(first.Events) != 0 {
			t.Fatalf("stale first frame: %+v", first)
		}
		waitIdle()
	}
	select {
	case <-attempts:
		t.Fatal("reconnection bypassed failure backoff")
	case <-time.After(100 * time.Millisecond):
	}
}
