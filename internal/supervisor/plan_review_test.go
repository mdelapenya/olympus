package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlanSupervisorRecoversMissedRequest(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	write := func(file string, b []byte) {
		if err := os.WriteFile(filepath.Join(dir, file), b, 0700); err != nil {
			t.Fatal(err)
		}
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	write("connect", []byte(fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestWorkerProcess$ -- pilot-guest\n", bin)))
	write("codex", []byte(`#!/bin/sh
set -eu
grep -q 'Sample plan'
echo ran >> "$HOME/calls"
echo '{"Verdict":"REQUEST_CHANGES","Body":"Add a rollback step."}'
`))
	a := assignmentFixture()
	original := "<@U2> https://github.com/sample/service/issues/42"
	a.Digest = key(original, "Title", "Body", a.Head)
	plan := "# Sample plan\n"
	st := DispatchState{ID: a.id(), Reviewer: "peer", Phase: "requested", Head: a.Head, Comment: a.commentPrefix() + "11", Request: "103.3", Acceptance: "102.2", Digest: key(plan)}
	if err = os.Mkdir(filepath.Join(dir, "one"), 0700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(a)
	write("one/assignment.json", raw)
	raw, _ = json.Marshal(handoff{key(a), st})
	write("one/dispatch.json", raw)
	p := policy()
	p.Team, p.TeamRoot, p.PlanInbox, p.PlansOnly = a.Team, a.TeamRoot, dir, true
	p.Author, p.Sender, p.Reviewer, p.Handle, p.Bot = a.Login, a.Bot, "reader[bot]", "peer", "U3"
	actor := "wrong"
	var comments []feedback
	var notices []message
	calls := 0
	svc := service{p, "github", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		var data any
		switch req.URL.Path {
		case "/graphql":
			data = map[string]any{"data": map[string]any{"viewer": map[string]string{"login": p.Reviewer}}}
		case "/api/auth.test":
			data = map[string]any{"ok": true, "user_id": p.Bot, "team_id": p.Workspace}
		case "/api/conversations.replies":
			var list []message
			switch req.URL.Query().Get("ts") {
			case a.Thread:
				list = []message{{User: a.Sender, Text: original, Ts: a.Thread}}
			case st.Request:
				list = append([]message{{User: actor, Ts: st.Request, Text: fmt.Sprintf("<@U3> Please discuss the proposed plan on GitHub <%s> [olympus:%s]", st.Comment, key(st.ID, "request"))}}, notices...)
			default:
				t.Fatal("unrelated thread")
			}
			data = map[string]any{"ok": true, "messages": list}
		case "/api/chat.postMessage":
			var msg map[string]string
			if json.NewDecoder(req.Body).Decode(&msg) != nil || msg["thread_ts"] != st.Request {
				t.Fatal(msg)
			}
			ts := fmt.Sprintf("104.%d", len(notices)+1)
			notices = append(notices, message{User: p.Bot, Ts: ts, Thread: st.Request, Text: msg["text"]})
			data = map[string]any{"ok": true, "channel": p.Channel, "ts": ts}
		case "/repos/sample/service/issues/42":
			data = map[string]any{"number": 42, "title": "Title", "body": "Body", "state": "open", "user": map[string]any{"login": a.Requester, "id": a.RequesterID}}
		case "/repos/sample/service/git/ref/heads/main":
			data = map[string]any{"object": map[string]string{"sha": a.Head}}
		case "/repos/sample/service/issues/42/comments":
			if req.Method == "POST" {
				var c feedback
				if json.NewDecoder(req.Body).Decode(&c) != nil {
					t.Fatal("comment")
				}
				c.ID = int64(12 + len(comments))
				c.URL = fmt.Sprintf("%s%d", a.commentPrefix(), c.ID)
				c.User.Login = p.Reviewer
				comments = append(comments, c)
				return nil, errors.New("connection lost after write")
			}
			c := feedback{ID: 11, URL: st.Comment, Body: plan + "\n<!-- olympus:" + st.ID + " -->"}
			c.User.Login = a.Login
			data = append([]feedback{c}, comments...)
		default:
			t.Fatal(req.URL)
		}
		raw, _ := json.Marshal(data)
		return response(string(raw)), nil
	})}}
	f := setup()
	tick := func(online bool) error {
		e := f.restart()
		e.Policy = p
		e.source = svc
		e.worker = bridge{filepath.Join(dir, "connect")}
		if !online {
			e.ready = func(context.Context) error { return offline }
		}
		return e.reviewCycle(t.Context(), svc)
	}
	if err = tick(false); !errors.Is(err, offline) || calls != 0 {
		t.Fatal(err, calls)
	}
	if err = tick(true); !errors.Is(err, changed) || len(notices) != 0 {
		t.Fatal(err, notices)
	}
	actor = a.Bot
	if err = tick(true); !errors.Is(err, unavailable) || len(comments) != 1 {
		t.Fatal(err, comments)
	}
	if err = tick(true); err != nil {
		t.Fatal(err)
	}
	before := calls
	if err = tick(true); err != nil || calls != before {
		t.Fatal("duplicate scan", err)
	}
	runs, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if string(runs) != "ran\n" || len(notices) != 2 || len(comments) != 1 || !strings.Contains(comments[0].Body, "rollback") || strings.Contains(string(f.disk), "rollback") {
		t.Fatal(string(runs), notices, comments)
	}
	// The original request remains the only Slack root. Lose the response to
	// every write and restart both participants between every transition.
	reviewer, reviewFixture := p, f
	p.Handle, p.Reviewer, p.Bot, p.Runtime, p.Guest, p.SandboxID = a.Handle, a.Login, a.Bot, a.Runtime, a.Guest, a.SandboxID
	p.Author, p.Sender = reviewer.Reviewer, reviewer.Bot
	svc.Policy = p
	f = setup()
	write("claude", []byte(`#!/bin/sh
set -eu
input=$(cat)
echo "$input" | grep -q 'original author'
echo "$input" | grep -q 'Add a rollback step'
echo revised >> "$HOME/calls"
echo '{"Verdict":"REVISED","Body":"Revert the deployment if metrics regress."}'
`))
	priorFeedback := comments[0].Body
	comments[0].Body = "edited"
	if err = tick(true); !errors.Is(err, changed) {
		t.Fatal("edited feedback allowed", err)
	}
	comments[0].Body = priorFeedback
	if err = tick(true); !errors.Is(err, unavailable) || len(comments) != 2 {
		t.Fatal(err, comments)
	}
	if err = tick(true); err != nil {
		t.Fatal(err)
	}
	author, authorFixture := p, f
	p, f = reviewer, reviewFixture
	svc.Policy = p
	write("codex", []byte(`#!/bin/sh
set -eu
grep -q 'Revert the deployment'
echo approved >> "$HOME/calls"
echo '{"Verdict":"APPROVE","Body":"Rollback addressed."}'
`))
	if err = tick(true); !errors.Is(err, unavailable) || len(comments) != 3 {
		t.Fatal(err, comments)
	}
	if err = tick(true); err != nil {
		t.Fatal(err)
	}
	before = calls
	if err = tick(true); err != nil {
		t.Fatal(err)
	}
	p, f = author, authorFixture
	svc.Policy = p
	if err = tick(true); err != nil || calls != before {
		t.Fatal("approval did not stop both sides", err)
	}
	runs, _ = os.ReadFile(filepath.Join(dir, "calls"))
	if string(runs) != "ran\nrevised\napproved\n" || len(notices) != 4 || !strings.Contains(notices[3].Text, "Plan approved") {
		t.Fatal(string(runs), notices)
	}

}

func TestReviewProviderScope(t *testing.T) {
	for _, test := range []struct {
		method, url, body string
		ok                bool
	}{
		{"GET", github + "/repos/sample/service/pulls?per_page=100", "", true},
		{"POST", github + "/graphql", `{"query":"{viewer{login}}"}`, true},
		{"POST", github + "/graphql", `{"query":"mutation {bad}"}`, false},
		{"GET", slack + "conversations.replies?channel=C1&ts=1.2", "", true},
		{"GET", slack + "conversations.history?channel=C2", "", false},
		{"POST", github + "/repos/sample/service/pulls/7/reviews", "{}", true},
		{"POST", github + "/repos/sample/other/issues/7/comments", "{}", false},
		{"POST", github + "/repos/sample/service/pulls/7/merge", "{}", false},
		{"GET", "https://api.github.com@other.invalid/repos/sample/service/pulls", "", false},
	} {
		r := providerRequest{test.method, test.url, json.RawMessage(test.body)}
		if _, err := r.authorizedRequest(t.Context(), "sample/service", "C1", "fixture-github", "fixture-slack"); (err == nil) != test.ok {
			t.Fatal(test.url)
		}
	}
}

func TestProviderBridgeEmptyGET(t *testing.T) {
	path := filepath.Join(t.TempDir(), "connect-provider")
	if err := os.WriteFile(path, []byte(`#!/bin/sh
set -eu
grep -q '"Body":null'
echo '{"Status":200,"Body":{"ok":true}}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	api := service{client: &http.Client{Transport: providerBridge{path: path, guest: "test"}}}
	var got struct{ OK bool }
	if err := api.api(t.Context(), "guest", slack+"auth.test", nil, &got); err != nil || !got.OK {
		t.Fatal(err)
	}
}

func TestReviewerPeerBindings(t *testing.T) {
	p := policy()
	p.AdditionalAuthors[0] = Candidate{"second[bot]", "U7"}
	p.NewPRsOnly = true
	if !p.valid() {
		t.Fatal("valid peer rejected")
	}
	svc := service{Policy: p, reader: "history"}
	svc.client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"10.1","user":"U1","text":"<@U2> %s %s"},{"ts":"11.1","user":"U7","text":"<@U2> %s %s"}]}`, p.url(1), head, p.url(1), head)), nil
	})}
	snap := newSnapshot()
	snap.Pulls[1] = Pull{Number: 1, Author: "second[bot]", Assigned: true, Open: true, Head: head}
	if err := svc.routeSlack(t.Context(), &Journal{}, snap); err != nil || len(snap.Requests) != 1 {
		t.Fatal(err, snap.Requests)
	}
	for _, r := range snap.Requests {
		if r.Actor != "U7" {
			t.Fatal("cross-author release")
		}
	}
	for _, peer := range []Candidate{{"reader[bot]", "U8"}, {"other", "U1"}, {"writer", "U9"}} {
		p.AdditionalAuthors[1] = peer
		if p.valid() {
			t.Fatal("duplicate identity accepted", peer)
		}
	}
}

func TestReviewProviderCredentials(t *testing.T) {
	const gh, bot = "fixture-github", "fixture-slack"
	const pulls = github + "/repos/sample/service/pulls"
	for _, tc := range []struct {
		url, githubToken, slackToken, want string
		wantErr                            error
	}{
		{pulls, gh, bot, gh, nil},
		{slack + "auth.test", gh, bot, bot, nil},
		{slack + "auth.test", gh, "", "", unavailable},
		{pulls, "", bot, "", unavailable},
		{"HTTPS://slack.com/api/auth.test", gh, bot, "", invalid},
		{"https://other.invalid/api/auth.test", gh, bot, "", invalid},
	} {
		r := providerRequest{Method: "GET", URL: tc.url}
		req, err := r.authorizedRequest(t.Context(), "sample/service", "C1", tc.githubToken, tc.slackToken)
		if err != tc.wantErr || (err != nil && req != nil) || (err == nil && req.Header.Get("Authorization") != "Bearer "+tc.want) {
			t.Errorf("incorrect credential routing for %s: %v", tc.url, err)
		}
	}
}

func TestFirstPlanHeader(t *testing.T) {
	j := &PlanReview{Comment: "link"}
	for verdict, want := range map[string]string{"": "Plan feedback on link", "APPROVE": "Plan approved · link", "REQUEST_CHANGES": "Changes requested · link"} {
		j.Verdict = verdict
		if got := planHeader(j); got != want {
			t.Fatal(got)
		}
	}
}
