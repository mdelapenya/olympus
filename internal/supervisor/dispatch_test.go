package supervisor

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func assignmentFixture() Assignment {
	return Assignment{Team: "sample", TeamRoot: "/team", Repo: "sample/service", Handle: "builder", Guest: "builder-box", SandboxID: "pinned", Runtime: "claude", Login: "builder[bot]", Bot: "U2", Sender: "U1", Workspace: "T1", Channel: "C1", Thread: "100.1", Issue: 42, Requester: "operator", RequesterID: 123, Base: "main", Head: head, Purpose: "issue-plan", Reviewers: map[string]Candidate{"peer": {"reader[bot]", "U3"}, "other": {"other[bot]", "U4"}}}
}
func TestAssignmentAuthority(t *testing.T) {
	a := assignmentFixture()
	m := message{User: a.Sender, Ts: a.Thread, Text: "to: builder <@U2> <https://github.com/sample/service/issues/42|issue #42>"}
	if !a.valid() || !a.matchesRequest(m) {
		t.Fatal("valid grant rejected")
	}
	for _, edit := range []func(*message){func(v *message) { v.User = a.Bot }, func(v *message) { v.Ts = "100.2" }, func(v *message) { v.Text += " <@U3>" }, func(v *message) { v.Text = strings.ReplaceAll(v.Text, "42", "43") }, func(v *message) { v.Text = strings.ReplaceAll(v.Text, "builder", "other") }} {
		bad := m
		edit(&bad)
		if a.matchesRequest(bad) {
			t.Fatal("bad request accepted", bad)
		}
	}
	m.Text = strings.TrimPrefix(m.Text, "to: builder ")
	if !a.matchesRequest(m) {
		t.Fatal("mention alone must route")
	}
	legacy := a
	legacy.Purpose = ""
	if legacy.valid() {
		t.Fatal("unapproved grant conversion")
	}
	for _, candidate := range []Candidate{{"builder", "U3"}, {"other", a.Bot}} {
		a.Reviewers["peer"] = candidate
		if a.valid() {
			t.Fatal("self review")
		}
	}
}
func TestAssignedAuthorChoosesReviewer(t *testing.T) {
	a := assignmentFixture()
	for h := range a.Reviewers {
		reviewer, doc, err := a.parseProposal("Reviewer: " + h + "\n# Proposal  \n")
		if err != nil || reviewer != h || doc != "# Proposal\n" {
			t.Fatal(reviewer, doc, err)
		}
	}
	for _, raw := range []string{"Reviewer: builder\n# Test", "Reviewer: outsider\n# Test", "Reviewer: peer\n# xoxb-testtoken", "no selection"} {
		if _, _, err := a.parseProposal(raw); err == nil {
			t.Fatal("invalid selection accepted")
		}
	}
}
func TestAuthorRecoversOwnAcceptance(t *testing.T) {
	a := assignmentFixture()
	w := assignedWorker{dispatchCall: dispatchCall{Grant: a, State: DispatchState{ID: a.id()}}, dir: t.TempDir()}
	posts := 0
	actor := a.Sender
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/chat.postMessage":
			posts++
			return response(`{"ok":true,"channel":"C1","ts":"101.1"}`), nil
		case "/api/conversations.replies":
			if strings.HasPrefix(req.URL.Query().Get("oldest"), "-") {
				t.Fatal("negative oldest hides Slack replies")
			}
			return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"101.1","thread_ts":"100.1","user":"%s","text":"Accepted [olympus:%s]"}]}`, actor, key(a.id(), "accept"))), nil
		default:
			t.Fatal(req.URL.Path)
			return nil, invalid
		}
	})}
	w.api = service{a.policy(), "git", "bot", "history", client}
	w.confirm = func() error { return ownership }
	if _, err := w.notice(t.Context(), "accept", a.Thread, "Accepted"); !errors.Is(err, ownership) || posts != 0 {
		t.Fatal(err, posts)
	}
	w.confirm = func() error { return nil }
	if _, err := w.notice(t.Context(), "accept", a.Thread, "Accepted"); !errors.Is(err, uncertain) {
		t.Fatal("trusted sender as author", err)
	}
	actor = a.Bot
	ts, err := w.notice(t.Context(), "accept", a.Thread, "Accepted")
	if err != nil || ts != "101.1" || posts != 1 {
		t.Fatal(ts, posts, err)
	}
	if _, err = os.Stat(filepath.Join(w.dir, "released")); !os.IsNotExist(err) {
		t.Fatal("acceptance released inference")
	}
	if w.once("released") != nil || !errors.Is(w.once("released"), uncertain) {
		t.Fatal("duplicate release")
	}
}

func TestDispatchRecoveryBudget(t *testing.T) {
	w := assignedWorker{dir: t.TempDir()}
	for range 3 {
		got, err := w.releaseMarker()
		if err != nil || w.once(got) != nil {
			t.Fatal(got, err)
		}
		if _, err = w.releaseMarker(); !errors.Is(err, uncertain) {
			t.Fatal("automatic retry", err)
		}
		w.RetryAfter = got
	}
}

func TestDirectedRequestReadsOnlyPostedThread(t *testing.T) {
	a := assignmentFixture()
	w := assignedWorker{dispatchCall: dispatchCall{Grant: a, State: DispatchState{ID: a.id()}}, dir: t.TempDir()}
	calls := 0
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Path == "/api/chat.postMessage" {
			return response(`{"ok":true,"channel":"C1","ts":"104.1"}`), nil
		}
		if req.URL.Path != "/api/conversations.replies" || req.URL.Query().Get("ts") != "104.1" {
			t.Fatal(req.URL)
		}
		return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"104.1","user":"U2","text":"Review [olympus:%s]"}]}`, key(a.id(), "request"))), nil
	})}
	w.api = service{a.policy(), "git", "bot", "history", client}
	w.confirm = func() error { return nil }
	ts, err := w.notice(t.Context(), "request", "", "Review")
	if err != nil || ts != "104.1" || calls != 2 {
		t.Fatal(ts, err, calls)
	}
}

func TestDispatchUnauthenticatedRuntimeCannotAccept(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\n[ \"$1\" = --version ]\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	w := assignedWorker{dispatchCall: dispatchCall{Grant: assignmentFixture()}, dir: dir}
	if err := w.produce(t.Context()); err == nil || !strings.Contains(err.Error(), "login") {
		t.Fatal(err)
	}
	for _, marker := range []string{"accept", "released", "checkout"} {
		if _, err := os.Stat(filepath.Join(dir, marker)); !os.IsNotExist(err) {
			t.Fatal(marker, err)
		}
	}
}

func TestPlanHandoff(t *testing.T) {
	a := assignmentFixture()
	dir := t.TempDir()
	ctx := t.Context()
	w := assignedWorker{dir: dir, dispatchCall: dispatchCall{Grant: a, State: DispatchState{ID: a.id()}}}
	checker := filepath.Join(dir, "check")
	if err := os.WriteFile(checker, []byte("#!/bin/sh\ngrep -qx '# Proposal'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OLYMPUS_CHECK", checker)
	answer := "Reviewer: other\n# Proposal"
	raw, _ := json.Marshal(answer)
	if err := os.WriteFile(filepath.Join(dir, "answer.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.stage(ctx, answer); err != nil {
		t.Fatal(err)
	}
	if w.State.Head != a.Head || w.State.Reviewer != "other" {
		t.Fatal(w.State)
	}
	link := a.commentPrefix() + "51"
	var comments = []feedback{}
	var posts, requests int
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/sample/service/issues/42/comments":
			if req.Method == "POST" {
				posts++
				var item feedback
				if err := json.NewDecoder(req.Body).Decode(&item); err != nil || !strings.HasPrefix(item.Body, "# Proposal\n") {
					t.Fatal(err, item)
				}
				item.User.Login = a.Login
				item.ID = 51
				item.URL = link
				comments = append(comments, item)
				return nil, errors.New("response lost")
			}
			data, _ := json.Marshal(comments)
			return response(string(data)), nil
		case "/api/chat.postMessage":
			requests++
			var payload map[string]string
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || !strings.HasPrefix(payload["text"], "<@U4> ") || strings.Contains(payload["text"], "to:") || !strings.Contains(payload["text"], link) {
				t.Fatal(err, payload)
			}
			return response(`{"ok":true,"channel":"C1","ts":"104.1"}`), nil
		case "/api/conversations.replies":
			return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"104.1","user":"U2","text":"Review [olympus:%s]"}]}`, key(a.id(), "request"))), nil
		default:
			t.Fatal(req.URL)
			return nil, invalid
		}
	})}
	w.api = service{a.policy(), "git", "bot", "history", client}
	w.Action = "checked"
	w.confirm = func() error { return ownership }
	if err := w.advance(ctx); !errors.Is(err, ownership) || posts != 0 {
		t.Fatal(err, posts)
	}
	w.confirm = func() error { return nil }
	if err := w.advance(ctx); err == nil {
		t.Fatal("lost response counted as success")
	}
	comments[0].User.Login = "other"
	if err := w.advance(ctx); !errors.Is(err, uncertain) {
		t.Fatal(err)
	}
	comments[0].User.Login = a.Login
	if err := w.advance(ctx); err != nil || w.State.Comment != link || w.State.Phase != "published" {
		t.Fatal(err, w.State)
	}
	w.Action = "published"
	original := comments[0].Body
	comments[0].Body += " edited"
	if err := w.advance(ctx); !errors.Is(err, changed) {
		t.Fatal(err)
	}
	comments[0].Body = original
	w.confirm = func() error { return ownership }
	if err := w.advance(ctx); !errors.Is(err, ownership) || requests != 0 {
		t.Fatal(err, requests)
	}
	w.confirm = func() error { return nil }
	if err := w.advance(ctx); err != nil || w.State.Phase != "requested" || requests != 1 || posts != 1 {
		t.Fatal(err, w.State, requests, posts)
	}
}

func TestPlanEvidence(t *testing.T) {
	a := assignmentFixture()
	prev := DispatchState{Phase: "checked", Head: a.Head, Reviewer: "peer", Acceptance: "101.1", Digest: "checked-plan"}
	next := prev
	next.Phase = "published"
	next.Comment = a.commentPrefix() + "51"
	if !a.validStep(prev, next) {
		t.Fatal(next)
	}
	for _, url := range []string{"", "https://github.com/sample/service/issues/43#issuecomment-51", a.commentPrefix() + "0", a.commentPrefix() + "51/extra"} {
		bad := next
		bad.Comment = url
		if a.validStep(prev, bad) {
			t.Fatal(url)
		}
	}
	next.Digest = "other"
	if a.validStep(prev, next) {
		t.Fatal("changed plan accepted")
	}
}

func TestReuseProposalKeepsAcceptanceAndReviewer(t *testing.T) {
	a := assignmentFixture()
	raw, _ := json.Marshal("Reviewer: peer\n# Original plan\n")
	old := a.id()
	a.ProposalSHA256 = fmt.Sprintf("%x", sha256.Sum256(raw))
	if a.id() == old || !a.valid() {
		t.Fatal("not a distinct approved execution")
	}
	root := t.TempDir()
	previous := filepath.Join(root, old)
	if err := os.Mkdir(previous, 0700); err != nil {
		t.Fatal(err)
	}
	saved, _ := json.Marshal(handoff{State: DispatchState{ID: old, Phase: "requested", Acceptance: "101.1", Reviewer: "peer"}})
	for name, b := range map[string][]byte{"checkpoint.json": saved, "answer.json": raw} {
		if err := os.WriteFile(filepath.Join(previous, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("OLYMPUS_CHECK", "/usr/bin/true")
	w := assignedWorker{dispatchCall: dispatchCall{Grant: a, State: DispatchState{ID: a.id()}}, dir: filepath.Join(root, a.id())}
	w.api = service{a.policy(), "git", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/conversations.replies" {
			t.Fatal("unexpected write")
		}
		return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"101.1","thread_ts":"100.1","user":"U2","text":"Accepted [olympus:%s]"}]}`, key(old, "accept"))), nil
	})}}
	if err := w.produce(t.Context()); err != nil || w.State.Acceptance != "101.1" || w.State.Reviewer != "peer" || w.State.Phase != "checked" {
		t.Fatal(err, w.State)
	}
	if err := os.WriteFile(filepath.Join(previous, "answer.json"), []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.produce(t.Context()); !errors.Is(err, changed) {
		t.Fatal("modified proposal accepted")
	}
}

func TestDirectedReleaseRechecks(t *testing.T) {
	a := assignmentFixture()
	text := "<@U2> https://github.com/sample/service/issues/42"
	a.Digest = key(text, "title", "body", a.Head)
	for _, change := range []string{"issue", "base", "ping", "lease", "none"} {
		w := assignedWorker{dispatchCall: dispatchCall{Grant: a}, dir: t.TempDir()}
		w.confirm = func() error {
			if change == "lease" {
				return ownership
			}
			return nil
		}
		w.api = service{a.policy(), "gh", "bot", "bot", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/graphql":
				return response(`{"data":{"viewer":{"login":"builder[bot]"}}}`), nil
			case "/api/auth.test":
				return response(`{"ok":true,"team_id":"T1","user_id":"U2"}`), nil
			case "/api/conversations.replies":
				m := text
				if change == "ping" {
					m += " edited"
				}
				return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"100.1","user":"U1","text":%q}]}`, m)), nil
			case "/repos/sample/service/issues/42":
				state := "open"
				if change == "issue" {
					state = "closed"
				}
				return response(fmt.Sprintf(`{"number":42,"state":%q,"title":"title","body":"body","user":{"login":"operator","id":123}}`, state)), nil
			default:
				ref := head
				if change == "base" {
					ref = base
				}
				return response(fmt.Sprintf(`{"object":{"sha":%q}}`, ref)), nil
			}
		})}}
		err := w.authorizeRelease(t.Context(), "released")
		_, stat := os.Stat(filepath.Join(w.dir, "released"))
		if (err == nil) != (change == "none") || (stat == nil) != (change == "none") {
			t.Fatal(change, err, stat)
		}
	}
}
