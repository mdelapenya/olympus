package supervisor

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func assignmentFixture() Assignment {
	return Assignment{Team: "sample", TeamRoot: "/team", Repo: "sample/service", Handle: "builder", Guest: "builder-box", SandboxID: "pinned", Runtime: "claude", Login: "builder[bot]", Bot: "U2", Sender: "U1", Workspace: "T1", Channel: "C1", Thread: "100.1", Issue: 42, Requester: "operator", RequesterID: 123, Base: "main", Head: head, Document: "docs/proposal.md", Reviewers: map[string]Candidate{"peer": {"reader[bot]", "U3"}, "other": {"other[bot]", "U4"}}}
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
	for _, path := range []string{"../docs/unsafe.md", "docs/../../.github/x.md", "docs/.git/config.md", "docs/file.sh", "/docs/absolute.md"} {
		if safeDocPath(path) {
			t.Fatal(path)
		}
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

func TestDispatchSavedProposal(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := assignmentFixture()
	w := assignedWorker{dir: dir}
	ctx := t.Context()
	work := filepath.Join(dir, "checkout")
	if err = os.MkdirAll(filepath.Join(work, "docs"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("OLYMPUS_CHECK", "/usr/bin/true")
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.name", "Test"}, {"config", "user.email", "test@example.invalid"}, {"commit", "--allow-empty", "-qm", "base"}} {
		if _, err = w.git(ctx, args...); err != nil {
			t.Fatal(args, err)
		}
	}
	a.Head, err = w.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	w.Grant = a
	answer := "Reviewer: other\n# Proposal"
	if err = w.stage(ctx, answer); err != nil {
		t.Fatal(err)
	}
	commit := w.State.Head
	w.State = DispatchState{}
	if err = w.stage(ctx, answer); err != nil || w.State.Head != commit || w.State.Reviewer != "other" {
		t.Fatal(w.State, err)
	}
	if err = w.stage(ctx, answer+" changed"); !errors.Is(err, changed) {
		t.Fatal(err)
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
