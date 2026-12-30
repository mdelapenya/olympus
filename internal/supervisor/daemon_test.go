package supervisor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
)

func daemonFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if os.Chmod(root, 0700) != nil {
		t.Fatal("chmod")
	}
	for handle, bot := range map[string]string{"first": "U2", "second": "U4", "third": "U5"} {
		p := policy()
		p.Handle, p.Bot, p.GuestAPI = handle, bot, true
		if handle == "third" {
			p.Workspace = "T2"
		}
		dir := filepath.Join(root, handle)
		if privatejson.Write(filepath.Join(dir, "policy.json"), p, 0600) != nil || privatejson.Write(filepath.Join(dir, "mentions.json"), mentionConfig{Since: "100.0"}, 0600) != nil {
			t.Fatal("fixture")
		}
	}
	if privatejson.Write(filepath.Join(root, "daemon.json"), []string{"first", "second", "third"}, 0600) != nil {
		t.Fatal("config")
	}
	return root
}

func TestDaemonSharedDiscovery(t *testing.T) {
	root := daemonFixture(t)
	groups, err := loadGroups(root)
	if err != nil || len(groups) != 2 {
		t.Fatal(groups, err)
	}
	g := groups[key("T1", "C1")]
	first, second := g.members[0], g.members[1]
	history, replies := 0, 0
	parent := message{Ts: "101.1", User: "U1", Text: "<@U2> private handoff", Replies: 1, LatestReply: "102.1"}
	reply := message{Ts: "102.1", Thread: "101.1", User: "U1", Text: "<@U4> private handoff"}
	svc := service{first.policy, "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		var rows []message
		switch req.URL.Path {
		case "/api/conversations.history":
			history++
			rows = []message{parent, {Ts: "103.1", User: "unknown", Text: reply.Text}, {Ts: "099.1", User: "U1", Text: reply.Text}}
		case "/api/conversations.replies":
			replies++
			rows = []message{parent, reply}
		default:
			t.Fatal(req.URL)
		}
		data, _ := json.Marshal(map[string]any{"ok": true, "messages": rows})
		return response(string(data)), nil
	})}}
	if err := g.scan(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	if history != 1 || replies != 1 || len(first.wake) != 1 || len(second.wake) != 1 {
		t.Fatal(history, replies)
	}
	raw, _ := os.ReadFile(g.path)
	if strings.Contains(string(raw), "private handoff") {
		t.Fatal("message persisted")
	}
	// Restart before consumption, then deliver the same work through the socket.
	groups, err = loadGroups(root)
	if err != nil {
		t.Fatal(err)
	}
	g = groups[key("T1", "C1")]
	first, second = g.members[0], g.members[1]
	f := setup()
	worker := &chatRunner{verdict: "ANSWER"}
	for range 2 {
		e := f.restart()
		e.feed = first
		e.worker = worker
		var box inbox
		if json.Unmarshal([]byte(`{"Refs":[{"channel":"C1","ts":"101.1","thread":"101.1","user":"U1"}]}`), &box) != nil {
			t.Fatal()
		}
		if err := e.receive(t.Context(), svc, first.config, box); err != nil {
			t.Fatal(err)
		}
		if len(e.Mentions) != 1 || worker.calls != 1 || history != 1 {
			t.Fatal(e.Mentions, worker.calls, history)
		}
	}
	if os.WriteFile(filepath.Join(first.dir, "journal.json"), f.disk, 0600) != nil {
		t.Fatal()
	}
	before := replies
	if err := g.scan(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	if history != 2 || replies != before || len(first.wake) != 0 || len(second.wake) != 0 {
		t.Fatal("replayed inbox")
	}
	if first.deliver(func(string, string, string, string, string) { t.Fatal("already delivered") }) != nil {
		t.Fatal()
	}
	var seen []string
	if second.deliver(func(ts, thread, user, via, digest string) {
		seen = append(seen, ts)
		if thread != "101.1" || user != "U1" || digest != key("U1", reply.Text) {
			t.Fatal("wrong routing")
		}
	}) != nil || len(seen) != 1 || seen[0] != "102.1" {
		t.Fatal(seen)
	}
}

func TestDaemonOwnershipAndIsolation(t *testing.T) {
	root := daemonFixture(t)
	t.Setenv("HOME", t.TempDir())
	for _, h := range []string{"first", "second", "third"} {
		if err := command(t.Context(), "pause", filepath.Join(root, h), io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if err := command(t.Context(), "drain", filepath.Join(root, "second"), io.Discard); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serveDaemon(ctx, root, io.Discard) }()
	for _, h := range []string{"first", "third"} {
		deadline := time.Now().Add(4 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(root, h, "report.json")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("healthy member did not start", h)
			}
			time.Sleep(time.Millisecond * 10)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "second", "report.json")); !os.IsNotExist(err) {
		t.Fatal("drained member launched")
	}
	if err := serveDaemon(ctx, root, io.Discard); err == nil {
		t.Fatal("duplicate daemon")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{{"first", "first"}, {"../first"}, {}} {
		if privatejson.Write(filepath.Join(root, "daemon.json"), bad, 0600) != nil {
			t.Fatal()
		}
		if _, err := loadGroups(root); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

func TestDaemonOfflineReaderFailover(t *testing.T) {
	root := daemonFixture(t)
	groups, err := loadGroups(root)
	if err != nil {
		t.Fatal(err)
	}
	group := groups[key("T1", "C1")]
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(root, "sbx"), []byte(`#!/bin/sh
echo '[{"name":"online","id":"fixture","status":"running"}]'
`), 0700); err != nil {
		t.Fatal(err)
	}
	roster := map[string]any{}
	for i, f := range group.members {
		p := &f.policy
		p.TeamRoot = root
		p.Guest = []string{"offline", "online"}[i]
		roster[p.Handle] = map[string]string{"Sandbox": p.Guest, "SandboxID": p.SandboxID, "Repository": p.Repo, "Runtime": p.Runtime, "Role": "engineer", "GitHubApp": p.Reviewer, "SlackBotUser": p.Bot}
	}
	if privatejson.Write(filepath.Join(root, "team", "agents.json"), roster, 0600) != nil {
		t.Fatal("roster")
	}
	bridge := `#!/bin/sh
case "$(cat)" in
 *auth.test*) echo '{"Status":200,"Body":{"ok":true,"team_id":"T1","user_id":"U4"}}';;
 *conversations.history*) echo '{"Status":200,"Body":{"ok":true,"messages":[{"ts":"102.1","user":"U1","text":"<@U2> question"}]}}';;
 *) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(group.members[1].dir, "connect-provider"), []byte(bridge), 0700); err != nil {
		t.Fatal(err)
	}
	if err := group.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	var st channelState
	if readPrivate(group.path, &st) != nil || st.Reader != "second" || len(st.Pending["U2"]) != 1 {
		t.Fatal(st)
	}
}

func TestSharedDiscoveryDefersReminders(t *testing.T) {
	f := setup()
	f.Requests = nil
	e := f.tick(t)
	f.now = f.now.Add(48 * time.Hour)
	e.feed = &subscription{path: filepath.Join(t.TempDir(), "channel.json"), config: mentionConfig{Since: "10.1"}}
	st := channelState{Version: 1, LastScan: f.now, Replies: map[string]ReplyCursor{"11.1": {Latest: "12.1", Count: 1}}}
	e.feed.policy = e.Policy
	for pass := range 3 {
		pending := pass < 2
		if pass == 1 {
			e.Mentions = map[string]*Mention{"12.1": {Job: Job{Phase: "waiting"}, Actor: e.Policy.Sender}}
		}
		if pass == 2 {
			e.Mentions["12.1"].ReadFailures = 2
		}
		if pass > 0 {
			st.Replies["11.1"] = ReplyCursor{Latest: "12.1", Count: 1, Seen: 1, Through: "12.1"}
		}
		if err := privatejson.WriteDurable(e.feed.path, st, 0600); err != nil {
			t.Fatal(err)
		}
		if err := e.cycle(t.Context()); err != nil || (len(f.Posts) == 0) != pending {
			t.Fatal(err, f.Posts)
		}
	}
}

func TestSharedMentionIndependentDelivery(t *testing.T) {
	root := daemonFixture(t)
	groups, err := loadGroups(root)
	if err != nil {
		t.Fatal(err)
	}
	g := groups[key("T1", "C1")]
	parent := message{Ts: "101.1", User: "U1", Text: "<@U2> <@U4> Please review #42", Replies: 1, LatestReply: "102.1"}
	reply := message{Ts: "102.1", Thread: parent.Ts, User: "U1", Text: "<@U4> Please review the plan.\n<@U2> Confirmed, I own it. <@U4> Thanks."}
	svc := service{g.members[0].policy, "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		rows := []message{parent}
		if req.URL.Path == "/api/conversations.replies" {
			rows = append(rows, reply)
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "messages": rows})
		return response(string(b)), nil
	})}}
	if err = g.scan(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	for i, f := range g.members {
		var seen []string
		if err = f.deliver(func(ts, thread, user, via, digest string) {
			seen = append(seen, ts)
			if thread != parent.Ts || user != "U1" {
				t.Fatal(thread, user)
			}
		}); err != nil || len(seen) != 2 {
			t.Fatal(seen, err)
		}
		p := f.policy
		if r, ok := p.request(parent.User, parent.Ts, parent.Ts, parent.Text, time.Now()); !ok || r.PR != 42 {
			t.Fatal(p.Bot, r)
		}
		if _, ok := p.request(reply.User, reply.Ts, parent.Ts, reply.Text, time.Now()); ok {
			t.Fatal("mixed instructions became a review")
		}
		if i == 0 {
			if err = privatejson.Write(filepath.Join(f.dir, "journal.json"), Journal{Mentions: map[string]*Mention{parent.Ts: {}, reply.Ts: {}}}, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err = g.scan(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	for i, f := range g.members {
		n := 0
		if err = f.deliver(func(string, string, string, string, string) { n++ }); err != nil || n != 2*i {
			t.Fatal(i, n, err)
		}
	}
}

func TestHistoryEvidenceSurvivesSocketDedup(t *testing.T) {
	for _, socket := range []bool{false, true} {
		x := newWakeFixture(t, "review")
		x.Mentions = nil
		x.Receipts = nil
		x.f.config = mentionConfig{Since: "2.0"}
		x.write("channel.json", channelState{Version: 1, Pending: map[string]map[string]channelRef{"U2": {"102.1": {Thread: "102.1", Actor: "U1", Via: "history", Digest: key("U1", "<@U2> Please review #42")}}}})
		var b inbox
		if socket {
			if err := json.Unmarshal([]byte(`{"Refs":[{"channel":"C1","ts":"102.1","thread":"102.1","user":"U1"}]}`), &b); err != nil {
				t.Fatal(err)
			}
		}
		if err := x.receive(t.Context(), x.svc, x.f.config, b); err != nil {
			t.Fatal(err)
		}
		if x.Mentions["102.1"].Phase != "retired" || len(x.Receipts) != 0 {
			t.Fatal(socket, x.Mentions, x.Receipts)
		}
	}
}

func TestHistoryAfterPersistedSocketReference(t *testing.T) {
	x := newWakeFixture(t, "review")
	x.Receipts = nil
	m := x.Mentions["102.1"]
	m.Phase, m.Verdict, m.Digest, m.Via = "waiting", "", "", "Socket Mode"
	if err := x.save(); err != nil {
		t.Fatal(err)
	}
	x.f.config = mentionConfig{Since: "2.0"}
	g := channelGroup{since: "2.0", path: x.f.path, members: []*subscription{x.f}}
	history := x.svc
	history.client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		return response(`{"ok":true,"messages":[{"ts":"102.1","user":"U1","text":"<@U2> Please review #42"}]}`), nil
	})}
	// Reconcile twice before the member can read the now edited message.
	for range 2 {
		if err := g.scan(t.Context(), history); err != nil {
			t.Fatal(err)
		}
	}
	if err := x.receive(t.Context(), x.svc, x.f.config, inbox{}); err != nil {
		t.Fatal(err)
	}
	if m.Phase != "retired" || len(x.Receipts) != 0 || m.Digest != key("U1", "<@U2> Please review #42") {
		t.Fatal(m, x.Receipts)
	}
}
