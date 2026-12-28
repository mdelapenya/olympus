package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInvestigationGuest(t *testing.T) {
	for _, runtime := range []string{"claude", "codex"} {
		t.Run(runtime, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("PATH", home+":"+os.Getenv("PATH"))
			git := func(args ...string) string {
				cmd := exec.Command("git", args...)
				cmd.Dir = home
				b, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatal(err, string(b))
				}
				return strings.TrimSpace(string(b))
			}
			write := func(path, text string) {
				if err := os.WriteFile(filepath.Join(home, path), []byte(text), 0700); err != nil {
					t.Fatal(err)
				}
			}
			git("init", "-q")
			git("config", "--global", "url."+home+".insteadOf", "https://github.com/sample/service.git")
			write("example.go", "package example\nfunc Existing() {}\n")
			write(".env", "private")
			write("secret.go", "ghp_abcdefghij")
			if err := os.Symlink(".env", filepath.Join(home, "link.go")); err != nil {
				t.Fatal(err)
			}
			git("add", "example.go", "link.go", "secret.go", ".env")
			git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "fixture")
			rev := git("rev-parse", "HEAD")
			bin, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			write("connect", fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestWorkerProcess$ -- pilot-guest\n", bin))
			write(runtime, `#!/bin/sh
set -eu
test ! -e source/.env && test ! -e source/secret.go && test ! -e source/link.go && test ! -e .git || exit 1
grep -q Existing source/example.go
grep -q 'check existing behavior'
echo '{"Verdict":"ANSWER","Body":"Existing behavior is in example.go:2"}'
`)
			p := policy()
			p.Runtime = runtime
			j := Job{Pull: Pull{Head: rev}, Execution: "investigate", mention: "reader", discussion: "check existing behavior"}
			r, err := (bridge{filepath.Join(home, "connect")}).run(t.Context(), p, j, func() error { return nil })
			if err != nil || r.Verdict != "ANSWER" {
				t.Fatal(err, r)
			}
			if citedSource("example.go:3", map[string]int{"example.go": 2}) {
				t.Fatal("invalid citation")
			}
		})
	}
}

type researchRunner struct{ called bool }

func (r *researchRunner) run(_ context.Context, _ Policy, j Job, accept func() error) (result, error) {
	if j.Head != head || !strings.Contains(j.discussion, "check existing behavior") {
		return result{}, invalid
	}
	if err := accept(); err != nil {
		return result{}, err
	}
	r.called = true
	return result{"ANSWER", "Existing behavior is in example.go:2"}, nil
}
func TestLinkedHandoff(t *testing.T) {
	for _, edit := range []bool{false, true} {
		p := policy()
		p.Role = "engineer"
		f := setup()
		e := f.restart()
		runner := &researchRunner{}
		e.worker = runner
		link := (service{Policy: p}).issueURL(42) + "#issuecomment-12345678901"
		ping := message{User: p.Chief, Ts: "110.1", Text: "<@U2> please read <" + link + "|comment>"}
		reads := 0
		svc := service{p, "github", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/conversations.history", "/api/conversations.replies":
				b, _ := json.Marshal(map[string]any{"ok": true, "messages": []message{ping}})
				return response(string(b)), nil
			case "/graphql":
				return response(`{"data":{"viewer":{"login":"reader"}}}`), nil
			case "/repos/sample/service/issues/42":
				return response(`{"number":42,"title":"Proposal"}`), nil
			case "/repos/sample/service/issues/42/comments":
				reads++
				body := "check existing behavior"
				if edit && reads == 3 {
					body = "edited"
				}
				return response(fmt.Sprintf(`[{"id":12345678901,"html_url":%q,"body":%q}]`, link, body)), nil
			case "/repos/sample/service/git/ref/heads/main":
				return response(fmt.Sprintf(`{"object":{"sha":%q}}`, head)), nil
			}
			t.Fatal(req.URL)
			return nil, invalid
		})}}
		cfg := mentionConfig{Since: "100.0", SourceBranch: "main"}
		err := e.receive(t.Context(), svc, cfg, inbox{})
		if !runner.called || reads != 3 || strings.Contains(string(f.disk), "check existing behavior") {
			t.Fatal(err, reads)
		}
		if edit {
			if err == nil || len(f.Posts) > 0 {
				t.Fatal("edited source accepted")
			}
		} else if err != nil || len(f.Posts) != 1 || e.Mentions[ping.Ts].Phase != "complete" {
			t.Fatal(err, f.events)
		}
	}
}

func TestInvestigationBoundary(t *testing.T) {
	p := policy()
	p.Role = "engineer"
	svc := service{Policy: p, client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) { t.Fatal(req.URL); return nil, invalid })}}
	link := "https://github.com/sample/service/issues/1#issuecomment-2"
	for _, m := range []message{
		{User: "extra", Text: link},
		{User: p.Chief, Text: link + " " + link},
		{User: p.Chief, Text: "https://github.com/other/service/issues/1#issuecomment-2"},
		{User: p.Chief, Text: "Please discuss the proposed plan on GitHub " + link},
		{User: p.Chief, Text: "hello"},
	} {
		if v, err := svc.investigate(t.Context(), "main", m); err != nil || v.Head != "" {
			t.Fatal(v, err)
		}
	}
}
