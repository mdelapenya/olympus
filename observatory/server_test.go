package observatory

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServerBoundary(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "reader.key")
	s, err := NewServer(ServerConfig{ReaderKeyFile: keyFile, ReadActivity: func(context.Context, string, string, int64, int64) (json.RawMessage, error) {
		return json.RawMessage(`{"rows":[]}`), nil
	}}, 7777)
	if err != nil {
		t.Fatal(err)
	}
	s.Publish(Snapshot{Agents: []View{{Name: "Agent"}}})
	key, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, host, target, origin, site, auth string
		status                                   int
	}{
		{"GET", "localhost:7777", "/", "", "cross-site", "", 200},
		{"GET", "localhost:7777", "/app.js?", "", "", "", 404},
		{"GET", "localhost:7777", "/%61pp.js", "", "", "", 404},
		{"GET", "localhost:7777", "/app.js", "", "cross-site", "", 403},
		{"GET", "localhost:7777", "/", "http://127.0.0.1:7777", "", "", 403},
		{"GET", "example.test:7777", "/", "", "", "", 403},
		{"HEAD", "localhost:7777", "/", "", "", "", 403},
		{"GET", "localhost:7777", "/read/Agent/threads/0/0", "", "same-origin", "Bearer " + string(key), 200},
		{"GET", "localhost:7777", "/read/Agent/threads/0/0", "", "", "Bearer " + string(key), 403},
		{"GET", "localhost:7777", "/read/Agent/threads/0/0", "", "same-origin", "Bearer fake", 403},
		{"GET", "localhost:7777", "/read/Other/threads/0/0", "", "same-origin", "Bearer " + string(key), 403},
		{"GET", "localhost:7777", "/read/Agent/unknown/0/0", "", "same-origin", "Bearer " + string(key), 404},
		{"GET", "localhost:7777", "/read/Agent/threads/9007199254740992/0", "", "same-origin", "Bearer " + string(key), 404},
	} {
		req := httptest.NewRequest(tc.method, tc.target, nil)
		req.Host = tc.host
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("Sec-Fetch-Site", tc.site)
		req.Header.Set("Authorization", tc.auth)
		res := httptest.NewRecorder()
		s.ServeHTTP(res, req)
		if res.Code != tc.status || res.Header().Get("X-Content-Type-Options") != "nosniff" || res.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s got %d, want %d with security headers", tc.method, tc.target, res.Code, tc.status)
		}
	}
}

func TestServerRejectsRemovedPendingMember(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	s, err := NewServer(ServerConfig{ReaderKeyFile: filepath.Join(t.TempDir(), "key"), ReadActivity: func(context.Context, string, string, int64, int64) (json.RawMessage, error) {
		close(entered)
		<-release
		return json.RawMessage(`{"rows":[]}`), nil
	}}, 7777)
	if err != nil {
		t.Fatal(err)
	}
	member := Snapshot{Agents: []View{{Name: "Agent"}}}
	s.Publish(member)
	req := httptest.NewRequest("GET", "/read/Agent/thread/1/0", nil)
	req.Host = "localhost:7777"
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Authorization", "Bearer "+s.secret)
	res := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { s.ServeHTTP(res, req); close(done) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("reader not entered")
	}
	s.Publish(Snapshot{})
	s.Publish(member)
	close(release)
	<-done
	if res.Code != 404 {
		t.Fatalf("got %d", res.Code)
	}
}

func TestServerEventsReconnect(t *testing.T) {
	listener := httptest.NewUnstartedServer(nil)
	defer listener.Close()
	port := listener.Listener.Addr().(*net.TCPAddr).Port
	s, err := NewServer(ServerConfig{Demo: true}, port)
	if err != nil {
		t.Fatal(err)
	}
	listener.Config.Handler = s
	listener.Start()
	client := listener.Client()
	client.Timeout = 2 * time.Second
	connect := func() (*http.Response, *bufio.Reader) {
		t.Helper()
		res, err := client.Get(listener.URL + "/events")
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
			t.Fatalf("invalid SSE response: %s", res.Status)
		}
		return res, bufio.NewReader(res.Body)
	}
	check := func(reader *bufio.Reader, prefix string) {
		t.Helper()
		line, err := reader.ReadString('\n')
		if err != nil || !strings.HasPrefix(line, prefix) {
			t.Fatalf("SSE line %q, err %v, want %q", line, err, prefix)
		}
		if line, err = reader.ReadString('\n'); err != nil || line != "\n" {
			t.Fatalf("SSE separator %q, err %v", line, err)
		}
	}
	res, reader := connect()
	check(reader, ": starting")
	s.Publish(Snapshot{Agents: []View{{Name: "Agent"}}})
	check(reader, `data: {"agents":[{"name":"Agent"`)
	res.Body.Close()
	res, reader = connect()
	defer res.Body.Close()
	check(reader, `data: {"agents":[{"name":"Agent"`)
}

func TestPublishEvictsSlowClient(t *testing.T) {
	s, err := NewServer(ServerConfig{}, 7777)
	if err != nil {
		t.Fatal(err)
	}
	queue := make(chan []byte, 1)
	s.clients[queue] = struct{}{}
	s.Publish(Snapshot{})
	s.Publish(Snapshot{})
	if len(s.clients) != 0 {
		t.Fatal("slow client retained")
	}
	<-queue
	if _, ok := <-queue; ok {
		t.Fatal("slow client queue open")
	}
}

func TestServerDemoAsset(t *testing.T) {
	for _, demo := range []bool{false, true} {
		s, err := NewServer(ServerConfig{Demo: demo}, 7777)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = "localhost:7777"
		res := httptest.NewRecorder()
		s.ServeHTTP(res, req)
		if res.Code != 200 || strings.Contains(res.Body.String(), "<html lang=\"en\" data-demo>") != demo {
			t.Fatalf("demo=%t, status=%d, incorrect HTML", demo, res.Code)
		}
	}
}

func TestServerEmptySoulReturnsNotFound(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(root, "team", "agent")
	if err := os.MkdirAll(alias, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(alias, "soul.md"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(ServerConfig{ProfilesRoot: root}, 7777)
	if err != nil {
		t.Fatal(err)
	}
	s.Publish(Snapshot{Agents: []View{{Name: "Agent"}}})
	req := httptest.NewRequest(http.MethodGet, "/soul/Agent", nil)
	req.Host = "localhost:7777"
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	res := httptest.NewRecorder()
	s.ServeHTTP(res, req)
	if res.Code != http.StatusNotFound {
		t.Fatalf("empty soul returned %d, want %d", res.Code, http.StatusNotFound)
	}
}

func TestServerPrivateProfileDelivery(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(root, "team", "agent")
	if err := os.MkdirAll(alias, 0700); err != nil {
		t.Fatal(err)
	}
	const soul = "# private-marker\n<script>alert(1)</script>"
	if err := os.WriteFile(filepath.Join(alias, "soul.md"), []byte(soul), 0600); err != nil {
		t.Fatal(err)
	}
	png := "\x89PNG\r\n\x1a\n"
	if err := os.WriteFile(filepath.Join(alias, "portrait.png"), []byte(png), 0600); err != nil {
		t.Fatal(err)
	}
	listener := httptest.NewUnstartedServer(nil)
	defer listener.Close()
	port := listener.Listener.Addr().(*net.TCPAddr).Port
	s, err := NewServer(ServerConfig{ProfilesRoot: root}, port)
	if err != nil {
		t.Fatal(err)
	}
	s.Publish(Snapshot{Agents: []View{{Name: "Agent"}}})
	listener.Config.Handler = s
	listener.Start()
	for _, tc := range []struct {
		path, site, mime, body string
		code                   int
	}{
		{"/soul/Agent", "same-origin", "text/plain; charset=utf-8", soul, 200},
		{"/portrait/Agent", "same-origin", "image/png", png, 200},
		{"/soul/agent", "same-origin", "", "", 404},
		{"/soul/Other", "same-origin", "", "", 404},
		{"/portrait/Agent", "", "", "", 404},
		{"/read/Agent/threads/0/0", "same-origin", "", "", 403},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Host = "127.0.0.1:" + s.port
		req.Header.Set("Sec-Fetch-Site", tc.site)
		res := httptest.NewRecorder()
		s.ServeHTTP(res, req)
		if res.Code != tc.code || res.Header().Get("Content-Type") != tc.mime || res.Body.String() != tc.body {
			t.Errorf("%s returned status %d and MIME %q", tc.path, res.Code, res.Header().Get("Content-Type"))
		}
	}
	client := listener.Client()
	client.Timeout = 2 * time.Second
	stream, err := client.Get(listener.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	line, err := bufio.NewReader(stream.Body).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, `data: {"agents":[{"name":"Agent"`) || strings.Contains(line, "private-marker") {
		t.Fatalf("unexpected public event: %q, %v", line, err)
	}
}
