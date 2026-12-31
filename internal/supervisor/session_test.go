package supervisor

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
)

const nativeID = "11111111-2222-4333-8444-555555555555"

func sessionFixture() (Policy, SessionGrant) {
	p := policy()
	p.Role = "engineer"
	p.GuestAPI = true
	return p, SessionGrant{Member: p.Handle, Repo: p.Repo, Issue: 42, Scope: "local", Workdir: "/work/private", TeamDir: "/work/team", Sender: p.Sender, Since: "101.1", Role: "author", Phase: "implementation", Head: head}
}
func TestSessionRoles(t *testing.T) {
	for _, test := range []struct {
		role, phase, text string
		pr                int
	}{
		{"author", "plan", "plan https://github.com/sample/service/issues/42", 0},
		{"reviewer", "plan", "review plan https://github.com/sample/service/issues/42", 0},
		{"author", "implementation", "implement https://github.com/sample/service/issues/42", 0},
		{"reviewer", "implementation", "review https://github.com/sample/service/pull/12", 12},
	} {
		p, g := sessionFixture()
		g.Role, g.Phase, g.PR = test.role, test.phase, test.pr
		m := message{User: p.Sender, Ts: "102.1", Text: "<@U2> " + test.text}
		if !g.valid(p) || !g.matches(p, m) || !strings.Contains(g.prompt(), "No commits") {
			t.Fatal(g)
		}
		m.User = "wrong"
		if g.matches(p, m) {
			t.Fatal("wrong actor")
		}
		m.User = p.Sender
		m.Text += " unexpected"
		if g.matches(p, m) {
			t.Fatal("ambiguous request")
		}
		g.Workdir = "/a/../b"
		if g.valid(p) {
			t.Fatal("invalid workdir")
		}
	}
}
func TestSessionResumption(t *testing.T) {
	p, g := sessionFixture()
	st := SessionStatus{State: "waiting", Session: nativeID, Event: "old", Boot: "first"}
	if sessionDue(st, g, "old", "first") || !sessionDue(st, g, "new", "first") {
		t.Fatal("delivery deduplication")
	}
	st.State = "running"
	if sessionDue(st, g, "new", "first") || !sessionDue(st, g, "old", "second") {
		t.Fatal("boot fence")
	}
	st.State = "blocked"
	if sessionDue(st, g, "new", "first") {
		t.Fatal("automatic replacement")
	}
	id := g.id(p)
	g.Resume++
	if !sessionDue(st, g, "new", "first") || g.id(p) != id {
		t.Fatal("operator resume")
	}
	st.Session = ""
	if sessionDue(st, g, "new", "first") {
		t.Fatal("missing session id")
	}
	for _, rt := range []string{"codex", "claude"} {
		p.Runtime = rt
		args := strings.Join(g.args(p, nativeID), " ")
		if !strings.Contains(args, "--name test --workdir /work/private -- ") || !strings.Contains(args, "resume") || !strings.Contains(args, nativeID) || strings.Contains(args, "dangerously") {
			t.Fatal(args)
		}
	}
}
func TestSessionStream(t *testing.T) {
	for _, rt := range []string{"codex", "claude"} {
		st := SessionStatus{Updated: time.Now()}
		stream := fmt.Sprintf("{\"type\":\"thread.started\",\"thread_id\":%q}\n", nativeID) + `{"type":"item.completed","item":{"type":"agent_message","text":"done\nOLYMPUS COMPLETE"}}`
		if rt == "claude" {
			stream = fmt.Sprintf("{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":%q}\n", nativeID) + `{"type":"result","subtype":"success","result":"done\nOLYMPUS COMPLETE"}`
		}
		var summary string
		saved := 0
		phase, err := sessionEvents(strings.NewReader("sbx starting\n"+stream), rt, &st, func() error { saved++; return nil }, &summary)
		if err != nil || phase != "complete" || st.Session != nativeID || saved != 1 || summary == "" {
			t.Fatal(err, st, phase)
		}
		if _, err = sessionEvents(strings.NewReader("truncated"), rt, &st, func() error { return nil }, &summary); err == nil {
			t.Fatal("assumed successful exit")
		}
	}
}
func TestDetachedSession(t *testing.T) {
	if os.Args[len(os.Args)-1] == "session-fixture" {
		dir := os.Getenv("HOME")
		if err := command(t.Context(), "session-run", dir, os.Stdout); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Run("author", func(t *testing.T) { checkDetached(t, "author") })
	t.Run("reviewer", func(t *testing.T) { checkDetached(t, "reviewer") })
	t.Run("thread", func(t *testing.T) { checkDetached(t, "thread") })
}
func checkDetached(t *testing.T, role string) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	p, g := sessionFixture()
	p.TeamRoot = dir
	write := func(path string, data any) {
		if err := privatejson.Write(filepath.Join(dir, path), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("policy.json", p)
	ticket := sessionTicket{Event: "ping", Thread: "102.1"}
	if role != "author" {
		c := reviewEnrollment{Member: p.Handle, Repo: p.Repo, Root: "/review", TeamDir: "/team", Since: "9.0"}
		if role == "thread" {
			c.EventsSince = "10.0"
			write("mentions.json", mentionConfig{Since: "10.0"})
			ticket.EventActor = p.Sender
			ticket.Event = "105.2"
			g = c.eventGrant(p, ticket.Thread)
		} else {
			g = c.grant(p, 31, head, p.Sender, "102.1")
			x := newWakeFixture(t, "review")
			ticket.Author = p.Author
			ticket.SourceDigest = x.Mentions[g.Request].Digest
			for id := range x.Receipts {
				x.ReviewSessions = map[int]ReviewSession{31: {Request: id, Head: head, Status: SessionStatus{Assignment: g.id(p)}}}
			}
			write("journal.json", x.Journal)
			write("mentions.json", mentionConfig{Since: "2.0"})
			ticket.Review = &g
			ticket.Event = head
		}
		write("review-sessions.json", c)
	} else {
		write("session.json", g)
	}
	ticket.Assignment = g.id(p)
	installSessionGuest(t, dir)
	if role != "reviewer" {
		m := &Mention{Job: Job{Request: "102.1", Thread: "102.1", Phase: "dispatched", Execution: key("mention", p.Workspace, p.Channel, p.Bot, "102.1")}, Actor: p.Sender}
		text := "<@U2> implement https://github.com/sample/service/issues/42"
		if role == "thread" {
			m.Request, m.Thread, m.Phase = ticket.Event, ticket.Thread, "event"
			m.Execution = key("mention", p.Workspace, p.Channel, p.Bot, m.Request)
			text = "<@U2> Please look at the previous messages"
		} else {
			write("mentions.json", mentionConfig{Since: "10.0"})
			ticket.Event = key(m.Request, "")
		}
		m.Digest = key(m.Actor, text)
		write("journal.json", Journal{Policy: p, Mentions: map[string]*Mention{m.Request: m}, SessionRequests: map[string]string{g.id(p): m.Request}})
		installReviewProvider(t, dir, "reader", head, text)
		if role == "thread" {
			path := filepath.Join(dir, "connect-provider")
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			script := strings.Replace(string(b), `"ts":"102.1","user":"U1"`, `"ts":"105.2","thread_ts":"102.1","user":"U1"`, 1)
			if err = os.WriteFile(path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
		}
	}
	write("session-ticket.json", ticket)
	checkSessionRunner(t, dir, p, g)
}

func installReviewProvider(t *testing.T, dir, reviewer, revision, text string) {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
IFS= read -r req || :
case "$req" in
 *graphql*) body='{"data":{"viewer":{"login":"reader"}}}' ;;
 *conversations.info*) body='{"ok":true,"channel":{"id":"C1","is_member":true}}' ;;
 *auth.test*) body='{"ok":true,"team_id":"T1","user_id":"U2"}' ;;
 *conversations.replies*) body='{"ok":true,"messages":[{"ts":"102.1","user":"U1","text":%q}]}' ;;
 *issues/42/comments*|*issues/31/comments*|*pulls/31/reviews*|*pulls/31/comments*) body='[]' ;;
 *issues/42*) body='{"number":42,"state":"open","labels":[{"name":"owner:reader"}]}' ;;
 *pulls/31*) body='{"number":31,"state":"open","user":{"login":"writer"},"body":"Reviewers: @%s","changed_files":1,"head":{"sha":%q},"base":{"sha":%q}}' ;;
 *) exit 1 ;;
esac
printf '{"Status":200,"Body":%%s}' "$body"
`, text, reviewer, revision, base)
	if err := os.WriteFile(filepath.Join(dir, "connect-provider"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
}
func installSessionGuest(t *testing.T, dir string) {
	installReviewProvider(t, dir, "reader", head, "<@U2> Please review #31")
	if err := privatejson.Write(filepath.Join(dir, "team/agents.json"), map[string]any{"reader": map[string]string{"sandbox": "test", "sandboxId": "fixture", "repository": "sample/service", "runtime": "codex", "role": "engineer", "githubApp": "reader", "slackBotUser": "U2"}}, 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
case "$1" in
ls) echo '[{"name":"test","id":"fixture","status":"running"}]' ;;
exec) echo 11111111-2222-4333-8444-555555555555 ;;
--no-input)
 for prompt do :; done
 case "$prompt" in
 *"
OLYMPUS COMPLETE
OLYMPUS WAITING
OLYMPUS BLOCKED"*) ;;
 *) exit 1 ;;
 esac
 echo ran >> "$HOME/calls"
 echo '{"type":"thread.started","thread_id":"11111111-2222-4333-8444-555555555555"}'
 echo '{"type":"item.completed","item":{"type":"agent_message","text":"OLYMPUS WAITING"}}' ;;
*) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "sbx"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
}

func checkSessionRunner(t *testing.T, dir string, p Policy, g SessionGrant) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		lock, err := sessionLock(dir)
		if err != nil {
			t.Fatal(err)
		}
		if other, err := sessionLock(dir); err == nil {
			other.Close()
			t.Fatal("competing runner")
		}
		cmd := exec.CommandContext(t.Context(), bin, "-test.run=^TestDetachedSession$", "--", "session-fixture")
		cmd.Env = []string{"PATH=" + dir, "HOME=" + dir}
		cmd.ExtraFiles = []*os.File{lock}
		out, err := cmd.CombinedOutput()
		lock.Close()
		if err != nil {
			t.Fatal(err, string(out))
		}
	}
	st, err := readSession(dir, p, g)
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || st.Turns != 1 || st.State != "waiting" || string(calls) != "ran\n" {
		b, _ := json.Marshal(st)
		t.Fatal(string(b), err, string(calls))
	}
}

func TestSessionMarkerContract(t *testing.T) {
	for _, test := range []struct {
		line, state string
		pr, issue   int
	}{
		{"OLYMPUS COMPLETE", "complete", 0, 0},
		{"OLYMPUS WAITING", "waiting", 0, 0},
		{"OLYMPUS BLOCKED", "blocked", 0, 0},
		{"OLYMPUS WAITING #N", "waiting", 42, 0},
		{"OLYMPUS WAITING issue #N", "waiting", 0, 42},
		{"OLYMPUS WAITING for another event", "waiting", 0, 0},
		{"OLYMPUS BLOCKED for a concrete blocker", "blocked", 0, 0},
		{"OLYMPUS WAITING for another event later", "", 0, 0},
		{"OLYMPUS COMPLETE despite failure", "", 0, 0},
		{"OLYMPUS WAITING #42 later", "", 0, 0},
	} {
		for _, ticket := range []sessionTicket{{}, {EventActor: "U1"}} {
			advertised := strings.Contains("\n"+ticket.markerInstructions()+"\n", "\n"+test.line+"\n")
			want := test.state != "" && !strings.Contains(test.line, " for ") && (ticket.EventActor != "" || !strings.Contains(test.line, "#N"))
			if advertised != want {
				t.Fatalf("advertised %q = %t for %+v", test.line, advertised, ticket)
			}
		}
		line := strings.Replace(test.line, "#N", "#42", 1)
		for _, runtime := range []string{"claude", "codex"} {
			st := SessionStatus{Session: nativeID, Updated: time.Now()}
			msg := "Reviewed.\n" + line
			stream := fmt.Sprintf(`{"type":"result","subtype":"success","result":%q}`, msg)
			if runtime == "codex" {
				stream = fmt.Sprintf(`{"type":"item.completed","item":{"type":"agent_message","text":%q}}`, msg)
			}
			var summary string
			state, err := sessionEvents(strings.NewReader(stream), runtime, &st, func() error { return nil }, &summary)
			if state != test.state || (err != nil) != (test.state == "") || st.PR != test.pr || st.Issue != test.issue {
				t.Fatalf("%s %q: %v %v %v", runtime, line, state, err, st)
			}
		}
	}
}

func TestReviewRevalidatedAfterPreparation(t *testing.T) {
	for _, test := range []string{"withdrawn", "removed", "advanced"} {
		t.Run(test, func(t *testing.T) {
			x := newWakeFixture(t, "review")
			dir := x.f.dir
			if err := x.run(); x.launches != 1 {
				t.Fatal(err)
			}
			t.Setenv("HOME", dir)
			t.Setenv("PATH", dir)
			installSessionGuest(t, dir)
			reviewer, revision, text := "reader", head, x.text
			switch test {
			case "withdrawn":
				text = "withdrawn"
			case "removed":
				reviewer = "other"
			case "advanced":
				revision = base
			}
			installReviewProvider(t, dir, reviewer, revision, text)
			p := x.Policy
			p.TeamRoot = dir
			lock, err := sessionLock(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			err = runLockedSession(t.Context(), dir, p, lock)
			if err != changed && err != reviewerRemoved {
				t.Fatal(err)
			}
			if test == "removed" {
				x.refreshReviews(dir)
				if x.ReviewSessions[31].RetiredAt.IsZero() || x.ReviewSessions[31].Request != "" {
					t.Fatal("removal lost", x.ReviewSessions)
				}
			}
			for _, name := range []string{"calls", "session-ticket.json"} {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Fatal(name, err)
				}
			}
		})
	}
}
