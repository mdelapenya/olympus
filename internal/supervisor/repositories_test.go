package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func extraReviewPolicy(t *testing.T) (Policy, map[string]Policy) {
	t.Helper()
	p := policy()
	p.Role = "engineer"
	p.GuestAPI = true
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "review-repositories.json"), []byte(`{"sample/tools":[{"Login":"other[bot]","Bot":"U4"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	routes, err := reviewPolicies(dir, p)
	if err != nil {
		t.Fatal(err)
	}
	return p, routes
}
func TestAdditionalReviewScope(t *testing.T) {
	p, routes := extraReviewPolicy(t)
	extra := routes["sample/tools"]
	text := "<@U2> Please review <" + extra.url(91) + ">"
	for _, tc := range []struct {
		actor, text string
		ok          bool
	}{
		{"U4", text, true}, {"U4", text + " " + head, true}, {"U1", text, false}, {"U4", "<@U2> review #91", false}, {"U4", text + " " + base + " " + head, false}, {"U4", text + " <@U3>", false}, {"U4", strings.Replace(text, "tools", "service", 1), false}, {"U4", text + " <" + p.url(2) + ">", false}, {"U4", text + " wrong", false},
	} {
		j := Journal{routes: routes}
		ok, err := j.routeReview(message{User: tc.actor, Text: tc.text, Ts: "11.1"}, "10.1", time.Now())
		if err != nil || ok != tc.ok {
			t.Fatal(tc, ok, err)
		}
	}
	for _, raw := range []string{`{"sample/service":[{"Login":"writer","Bot":"U1"}]}`, `{"sample/tools":[]}`, `{"sample/../tools":[{"Login":"writer","Bot":"U1"}]}`, `{"sample/tools":[{"Login":"reader","Bot":"U2"}]}`} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "review-repositories.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := reviewPolicies(dir, p); err == nil {
			t.Fatal(raw)
		}
	}
}
func TestAdditionalReviewAfterRestart(t *testing.T) {
	p, routes := extraReviewPolicy(t)
	p.NewPRsOnly = true
	extra := routes["sample/tools"]
	extra.NewPRsOnly = true
	routes[extra.Repo] = extra
	f := setup()
	e := f.restart()
	e.Policy = p
	e.routes = routes
	e.Jobs[91] = &Job{Pull: Pull{Number: 91}, Execution: "primary", Phase: "complete"}
	ping := message{User: "U4", Ts: "110.1", Text: "<@U2> review <" + extra.url(91) + "> " + head}
	posts, reviews := 0, 0
	var body string
	author := "other[bot]"
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/conversations.history", "/api/conversations.replies":
			b, _ := json.Marshal(map[string]any{"ok": true, "messages": []message{ping}})
			return response(string(b)), nil
		case "/graphql":
			return response(`{"data":{"viewer":{"login":"reader"}}}`), nil
		case "/api/auth.test":
			return response(`{"ok":true,"team_id":"T1","user_id":"U2"}`), nil
		case "/repos/sample/tools/pulls/91":
			return response(fmt.Sprintf(`{"number":91,"state":"open","created_at":"2026-01-02T00:00:00Z","changed_files":1,"body":"Reviewers: @reader","user":{"login":%q},"head":{"sha":%q},"base":{"sha":%q}}`, author, head, base)), nil
		case "/repos/sample/tools/issues/91/comments":
			return response("[]"), nil
		case "/api/chat.postMessage":
			posts++
			return response(`{"ok":true,"channel":"C1","ts":"110.2"}`), nil
		case "/repos/sample/tools/pulls/91/reviews":
			if req.Method == "POST" {
				var in map[string]string
				if json.NewDecoder(req.Body).Decode(&in) != nil || in["commit_id"] != head {
					t.Fatal(in)
				}
				reviews++
				body = in["body"]
				return response(`{"id":42}`), nil
			}
			b, _ := json.Marshal([]any{map[string]any{"id": 42, "user": map[string]string{"login": "reader"}, "body": body, "state": "CHANGES_REQUESTED", "commit_id": head, "html_url": extra.url(91) + "#pullrequestreview-42"}})
			return response(string(b)), nil
		}
		t.Fatal("unexpected inventory read or wrong repo", req.URL)
		return nil, invalid
	})}
	svc := service{p, "github", "bot", "bot", client}
	if err := e.receive(t.Context(), svc, mentionConfig{Since: "100.0", Senders: []string{"U4"}}, inbox{}); err != nil {
		t.Fatal(err)
	}
	if e.Mentions[ping.Ts].Verdict != "REVIEW" || len(e.Receipts) != 0 || len(f.events) != 0 {
		t.Fatal(e.Mentions, f.events)
	}
	svc.Policy = extra
	tick := func() {
		e = f.restart()
		st := e.Repositories[extra.Repo]
		if st == nil {
			t.Fatal("missing route")
		}
		if err := e.repositoryCycle(t.Context(), st, svc, e.ready); err != nil {
			t.Fatal(err)
		}
		if e.Jobs[91].Execution != "primary" {
			t.Fatal(e.Jobs[91])
		}
	}
	author = "different"
	tick()
	if reviews != 0 || posts != 0 {
		t.Fatal("wrong author")
	}
	author = "other[bot]"
	tick()
	tick()
	tick()
	e = f.restart()
	if e.Runs != 1 || posts != 2 || reviews != 1 || e.Repositories[extra.Repo].Jobs[91].Phase != "complete" || e.requests(f.now)[0].Repo != extra.Repo {
		t.Fatal(e.Runs, posts, reviews, e.requests(f.now), f.events)
	}
}
func TestProviderBridgeRepository(t *testing.T) {
	file := filepath.Join(t.TempDir(), "connect-provider")
	if err := os.WriteFile(file, []byte("#!/bin/sh\ntest \"$1\" = guest && test \"$2\" = sample/tools || exit 1\ncat >/dev/null\necho '{\"Status\":200,\"Body\":{}}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	svc := service{github: "guest", client: &http.Client{Transport: providerBridge{path: file, guest: "guest", repo: "sample/tools"}}}
	var result map[string]string
	if err := svc.api(context.Background(), "guest", "https://api.github.com/repos/sample/tools/pulls/1", nil, &result); err != nil {
		t.Fatal(err)
	}
}

func TestSecondaryThreadCannotAdmitSibling(t *testing.T) {
	_, routes := extraReviewPolicy(t)
	p := routes["sample/tools"]
	p.AdditionalAuthors[0] = Candidate{Login: "peer", Bot: "U5"}
	root := message{User: "U5", Ts: "110.1", Text: "<@U2> review <" + p.url(91) + "> " + head}
	sibling := message{User: "U4", Ts: "111.1", Thread: root.Ts, Text: root.Text}
	j := Journal{routes: map[string]Policy{p.Repo: p}}
	ok, err := j.routeReview(root, root.Ts, time.Now())
	if !ok || err != nil {
		t.Fatal(err)
	}
	svc := service{p, "github", "bot", "bot", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		b, _ := json.Marshal(map[string]any{"ok": true, "messages": []message{root, sibling}})
		return response(string(b)), nil
	})}}
	for _, admit := range []bool{false, true} {
		if admit {
			if ok, err = j.routeReview(sibling, root.Ts, time.Now()); !ok || err != nil {
				t.Fatal(err)
			}
		}
		snap := newSnapshot()
		snap.Pulls[91] = Pull{Number: 91, Author: p.Author, Open: true, Assigned: true, Head: head}
		if err = svc.routeSlack(t.Context(), &Journal{Receipts: j.Repositories[p.Repo].Receipts}, snap); err != nil || (len(snap.Requests) == 1) != admit {
			t.Fatal(err, snap.Requests)
		}
	}
}

func TestReportSeparatesReviewRepositories(t *testing.T) {
	e := setup().restart()
	e.Jobs[91] = &Job{Pull: Pull{Number: 91}, Phase: "complete"}
	e.Repositories = map[string]*RepositoryReviews{"sample/tools": {Jobs: map[int]*Job{91: {Pull: Pull{Number: 91}, Phase: "running", ReviewInterrupted: true}}}}
	path := filepath.Join(t.TempDir(), "report.json")
	if err := e.report(path, false); err != nil {
		t.Fatal(err)
	}
	r := ReadReport(path)
	if r == nil || len(r.Work) != 2 || r.Work[0].Repo != e.Policy.Repo || r.Work[1].Repo != "sample/tools" || r.Work[1].Phase != "blocked" {
		t.Fatal(r)
	}
}
