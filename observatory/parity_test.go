package observatory

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParityLinkedGitEvents(t *testing.T) {
	root := t.TempDir()
	repo, linked := filepath.Join(root, "repo"), filepath.Join(root, "linked")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	git := func(dir string, args ...string) {
		t.Helper()
		flags := []string{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + filepath.Join(root, "no-hooks")}
		cmd := exec.CommandContext(ctx, "git", append(flags, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture git %v: %v: %s", args, err, output)
		}
	}
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git(root, "init", repo)
	git(repo, "commit", "--allow-empty", "-m", "private-subject")
	git(repo, "worktree", "add", "--detach", linked)
	file := filepath.Join(linked, "private-file")
	write(file, "private-first")
	mapping := filepath.Join(root, "private-mapping.json")
	repoJSON, err := json.Marshal(repo)
	if err != nil {
		t.Fatal(err)
	}
	write(mapping, `{"Fixture":{"host":`+string(repoJSON)+`}}`)

	web := httptest.NewUnstartedServer(nil)
	port := web.Listener.Addr().(*net.TCPAddr).Port
	observatory, err := NewServer(ServerConfig{}, port)
	if err != nil {
		t.Fatal(err)
	}
	web.Config.Handler = observatory
	web.Start()
	defer web.Close()
	client := web.Client()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, web.URL+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	connect := func() *http.Response {
		t.Helper()
		response, err := client.Do(request.Clone(ctx))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		if response.StatusCode != 200 {
			t.Fatalf("SSE status %d", response.StatusCode)
		}
		return response
	}
	wait := func(stream *bufio.Scanner, match func(Snapshot) bool) {
		t.Helper()
		for stream.Scan() {
			line := stream.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			for _, secret := range []string{"private-", root, "fingerprint", "\"reader\":true", "\"macReader\":true"} {
				if strings.Contains(line, secret) {
					t.Fatalf("unexpected SSE field or value %q", secret)
				}
			}
			var snapshot Snapshot
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &snapshot); err != nil {
				t.Fatal(err)
			}
			if match(snapshot) {
				return
			}
		}
		t.Fatalf("SSE ended before expected snapshot: %v", stream.Err())
	}
	initial := connect()
	defer initial.Body.Close()
	stream := bufio.NewScanner(initial.Body)
	if !stream.Scan() || stream.Text() != ": starting" {
		t.Fatalf("unexpected SSE prelude %q", stream.Text())
	}
	collection := Collection{Mapping: mapping, Period: 100 * time.Millisecond}
	done := make(chan struct{})
	go func() {
		defer close(done)
		collection.Collect(ctx, observatory.Publish)
	}()
	defer func() { cancel(); <-done }()
	wait(stream, func(s Snapshot) bool {
		if len(s.Agents) != 1 || s.Agents[0].Checked == nil {
			return false
		}
		if *s.Agents[0].Checked != 2 || s.Agents[0].Files == nil || *s.Agents[0].Files != 1 || len(s.Events) != 0 {
			t.Fatalf("unexpected linked worktree baseline %+v", s)
		}
		return true
	})
	event := func(kind string) func(Snapshot) bool {
		return func(s Snapshot) bool {
			return len(s.Events) > 0 && s.Events[0].Kind == kind && s.Events[0].Name == "Fixture"
		}
	}
	write(file, "private-second-edit")
	wait(stream, event("Workspace edited"))
	git(linked, "add", "--", filepath.Base(file))
	git(linked, "commit", "-m", "private-commit")
	wait(stream, event("Local commit"))
	initial.Body.Close()
	reconnected := connect()
	defer reconnected.Body.Close()
	wait(bufio.NewScanner(reconnected.Body), event("Local commit"))
}

func TestParityDemoSyntheticRootCLI(t *testing.T) {
	t.Setenv("PORT", "0")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	done := make(chan int, 1)
	go func() {
		defer writer.Close()
		done <- Run(ctx, []string{"observatory", "demo"}, writer, io.Discard)
	}()
	urls := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(reader).ReadString('\n')
		_, url, _ := strings.Cut(strings.TrimSpace(line), " · ")
		urls <- url
	}()
	var url string
	select {
	case url = <-urls:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !strings.HasPrefix(url, "http://127.0.0.1:") {
		t.Fatalf("unexpected demo URL %q", url)
	}
	for _, fixture := range []struct {
		path string
		code int
		text string
	}{
		{"/", 200, "data-demo"},
		{"/demo.js", 200, "export const villageLabels"},
		{"/read/Fixture/threads/0/0", 403, ""},
		{"/probe.cjs", 404, ""},
	} {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, url+fixture.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != fixture.code || !strings.Contains(string(data), fixture.text) {
			t.Fatalf("unexpected demo response for %s: %d, %v", fixture.path, response.StatusCode, err)
		}
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("demo exit %d", code)
	}
}
