package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

type chatRunner struct {
	calls   int
	verdict string
}

func (c *chatRunner) run(_ context.Context, p Policy, j Job, accept func() error) (result, error) {
	if j.mention != p.Handle || j.Number != 0 || !strings.Contains(j.discussion, "handoff") {
		panic("missing thread")
	}
	if err := accept(); err != nil {
		return result{}, err
	}
	c.calls++
	return result{c.verdict, "I received the handoff."}, nil
}

func TestMentionRoutesWithoutGitHub(t *testing.T) {
	for _, verdict := range []string{"HANDOFF", "ANSWER", "REVIEW"} {
		t.Run(verdict, func(t *testing.T) {
			f := setup()
			p := policy()
			worker := &chatRunner{verdict: verdict}
			var box inbox
			if json.Unmarshal([]byte(`{"Refs":[{"channel":"C1","ts":"110.1","thread":"103.1","user":"U1"}]}`), &box) != nil {
				t.Fatal()
			}
			root := message{User: "U1", Ts: "103.1", Text: "handoff"}
			ping := message{User: "U1", Ts: "110.1", Text: "<@U2> please take over. <@U3> ownership confirmed.", Thread: "103.1"}
			svc := service{p, "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				var messages []message
				switch req.URL.Path {
				case "/api/conversations.history":
					messages = []message{root, {Ts: "107.1", User: p.Bot, Text: "<@U2> self"}, {Ts: "108.1", User: "other", Text: "<@U2> wrong"}, {Ts: "109.1", User: "U1", Text: "<@U4> <@U3> other recipients"}}
				case "/api/conversations.replies":
					if req.URL.Query().Get("ts") != root.Ts {
						t.Fatal("unrelated thread")
					}
					messages = []message{root, ping}
				default:
					t.Fatal(req.URL)
				}
				raw, _ := json.Marshal(map[string]any{"ok": true, "messages": messages})
				return response(string(raw)), nil
			})}}
			for range 2 {
				e := f.restart()
				e.worker = worker
				if err := e.receive(t.Context(), svc, mentionConfig{Since: "100.0"}, box); err != nil {
					t.Fatal(err)
				}
				routed := e.Mentions[ping.Ts]
				if routed == nil || routed.Phase != "complete" || (routed.Routing != "") != (verdict != "ANSWER") {
					t.Fatal(routed)
				}
				for _, ts := range []string{"107.1", "108.1"} {
					denied := e.Mentions[ts]
					if denied == nil || denied.Phase != "retired" || denied.Routing != "sender-ineligible" {
						t.Fatalf("missing terminal disposition for %s: %+v", ts, denied)
					}
				}
				if len(e.Mentions) != 3 || e.Mentions["109.1"] != nil || len(e.Jobs) != 0 || len(f.Posts) != 1 || worker.calls != 1 ||
					!slices.Equal(f.events, []string{"claim", "post:" + root.Ts, "close"}) || strings.Contains(string(f.disk), "please take over") {
					t.Fatal(e.Mentions, f.events)
				}
			}
		})
	}
}
func TestHistoryRoutesToReviewerWithoutSecondWorker(t *testing.T) {
	f := setup()
	e := f.restart()
	p := policy()
	ping := message{Ts: "101.1", User: p.Sender, Text: "<@U2> Please review " + p.url(42) + " " + head}
	svc := service{p, "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "slack.com" {
			t.Fatal(req.URL)
		}
		raw, _ := json.Marshal(map[string]any{"ok": true, "messages": []message{ping}})
		return response(string(raw)), nil
	})}}
	if err := e.receive(t.Context(), svc, mentionConfig{Since: "100.0"}, inbox{}); err != nil {
		t.Fatal(err)
	}
	if len(e.Receipts) != 1 || e.Receipts["T1/C1/101.1"].Head != head || len(f.events) != 0 {
		t.Fatal(e.Receipts, f.events)
	}
}
func TestMentionReplyScope(t *testing.T) {
	for _, r := range []result{{"APPROVE", "yes"}, {"ANSWER", "<@U1> hi"}, {"ANSWER", "@channel"}, {"ANSWER", "[olympus:abc]"}, {"ANSWER", "https://example.org"}} {
		if r.validFor("reader") {
			t.Fatal("unsafe Slack output")
		}
	}
	if (result{"HANDOFF", "received"}).valid() {
		t.Fatal("chat authorized a review")
	}
}

func TestSandboxCodexKeepsOnlyProxy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	for _, domain := range []string{"chatgpt.com", "invalid.example"} {
		config := `model_provider = "sandboxd"
sandbox_mode = "danger-full-access"
[model_providers.sandboxd]
base_url = "https://` + domain + `/backend-api/codex"
experimental_bearer_token = "scoped-value"
[mcp_servers.gateway]
url = "unrelated"
`
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := process(t.Context(), "codex", "exec", "--ignore-user-config", "-")
		sandboxCodex(cmd)
		args := strings.Join(cmd.Args, " ")
		if strings.Contains(args, "scoped-value") || strings.Contains(args, "danger-full-access") || strings.Contains(args, "unrelated") || (domain == "chatgpt.com") != strings.Contains(strings.Join(cmd.Env, " "), "OLYMPUS_CODEX_PROXY=scoped-value") {
			t.Fatal("unsafe provider configuration")
		}
	}
}

func TestBusyChannelAndFailedMentionsDoNotStarveFreshWork(t *testing.T) {
	f := setup()
	p := policy()
	worker := &chatRunner{verdict: "ANSWER"}
	var messages []message
	for i := 100; i < 517; i++ {
		m := message{User: p.Sender, Ts: strconv.Itoa(i) + ".1", Text: "ordinary traffic"}
		if i < 104 || i == 516 {
			m.Text = "<@U2> handoff"
		}
		messages = append(messages, m)
	}
	lookups := 0
	svc := service{p, "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		var list []message
		switch req.URL.Path {
		case "/api/conversations.history":
			list = messages
		case "/api/conversations.replies":
			lookups++
			if req.URL.Query().Get("ts") != "516.1" {
				return nil, unavailable
			}
			list = messages[416:]
		default:
			t.Fatal(req.URL)
		}
		raw, _ := json.Marshal(map[string]any{"ok": true, "messages": list})
		return response(string(raw)), nil
	})}}
	for range 2 {
		e := f.restart()
		e.worker = worker
		_ = e.receive(t.Context(), svc, mentionConfig{Since: "100.0"}, inbox{})
		if len(e.Mentions) != 5 {
			t.Fatal("unrelated traffic enqueued")
		}
	}
	e := f.restart()
	e.worker = worker
	_ = e.receive(t.Context(), svc, mentionConfig{Since: "100.0"}, inbox{})
	if lookups != 7 || !e.Mentions["101.1"].RetryAt.After(f.now) {
		t.Fatal("retried before deadline", lookups)
	}
	f.now = f.now.Add(2 * time.Minute)
	e = f.restart()
	e.worker = worker
	_ = e.receive(t.Context(), svc, mentionConfig{Since: "100.0"}, inbox{})
	if e.Mentions["101.1"].awaitingDiscovery() {
		t.Fatal("failed item blocked discovery")
	}
	if worker.calls != 1 || lookups != 11 || len(f.Posts) != 1 {
		t.Fatal(worker.calls, lookups, f.events)
	}
}

func TestThreadRecoveryAfterRestart(t *testing.T) {
	f := setup()
	p := policy()
	worker := &chatRunner{verdict: "ANSWER"}
	root := message{User: "U1", Ts: "101.1", Text: "handoff", Replies: 2, LatestReply: "301.1"}
	ping := message{User: "U1", Ts: "301.1", Thread: root.Ts, Text: "<@U2> received?"}
	other := message{User: "U3", Ts: "102.1", Text: "other", Replies: 1, LatestReply: "302.1"}
	fail := true
	otherReads := 0
	svc := service{p, "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		q := req.URL.Query()
		var list []message
		cursor := ""
		switch req.URL.Path {
		case "/api/conversations.history":
			if q.Get("latest") == "" {
				list = []message{{Ts: "400.1", User: "U3", Text: "channel noise"}}
				cursor = "older"
			} else if q.Get("latest") == "400.1" {
				list = []message{root, other}
			} else {
				t.Fatal(q)
			}
		case "/api/conversations.replies":
			if q.Get("ts") == other.Ts {
				otherReads++
				list = []message{other, {User: "U3", Ts: "302.1", Thread: other.Ts, Text: "other"}}
			} else if q.Get("ts") != root.Ts {
				t.Fatal(q)
			} else if q.Get("oldest") == "0" {
				list = []message{root, ping}
			} else if q.Get("cursor") == "" {
				list = []message{root, {User: "U3", Ts: "300.1", Thread: root.Ts, Text: "noise"}}
				cursor = "next"
			} else if q.Get("cursor") == "next" {
				if fail {
					return nil, unavailable
				}
				list = []message{ping}
			} else {
				t.Fatal(q)
			}
		default:
			t.Fatal(req.URL)
		}
		raw, _ := json.Marshal(map[string]any{"ok": true, "messages": list, "response_metadata": map[string]string{"next_cursor": cursor}})
		return response(string(raw)), nil
	})}}
	for i := range 6 {
		e := f.restart()
		e.worker = worker
		var box inbox
		if i == 4 {
			if err := json.Unmarshal([]byte(`{"Refs":[{"channel":"C1","ts":"301.1","thread":"101.1","user":"U1"}]}`), &box); err != nil {
				t.Fatal(err)
			}
		}
		err := e.receive(t.Context(), svc, mentionConfig{Since: "200.0"}, box)
		if i == 1 {
			if err == nil || e.ReplyCursors[root.Ts].Through != "" || e.ReplyCursors[other.Ts].Through != "302.1" {
				t.Fatal("partial page advanced or blocked independent thread")
			}
			fail = false
		} else if err != nil {
			t.Fatal(err)
		}
		if i >= 2 && (e.ReplyCursors[root.Ts].Through != ping.Ts || e.Mentions[ping.Ts].Thread != root.Ts || worker.calls != 1 || len(f.Posts) != 1) {
			t.Fatal(e.ReplyCursors, f.events)
		}
	}
	if otherReads != 1 {
		t.Fatal("unchanged thread fetched again")
	}
}

func TestShortReviewResolvesAssignedHead(t *testing.T) {
	p := policy()
	for _, text := range []string{"<@U2> review #42", "<@U2>, please review PR #42?"} {
		svc := service{p, "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			raw, _ := json.Marshal(map[string]any{"ok": true, "messages": []message{{User: "U1", Ts: "102.1", Thread: "100.1", Text: text}}})
			return response(string(raw)), nil
		})}}
		snap := newSnapshot()
		snap.Pulls[42] = Pull{Number: 42, Head: head, Author: p.Author, Assigned: true, Open: true}
		if err := svc.messages(t.Context(), snap, "100.1"); err != nil {
			t.Fatal(err)
		}
		r := snap.Requests["T1/C1/102.1"]
		if r.PR != 42 || r.Head != head || r.Actor != "U1" || r.Thread != "100.1" {
			t.Fatal(r)
		}
	}
	for _, text := range []string{"<@U2> don't review #42", "<@U2> review #42 or #43", "<@U2> review #42 deadbeef", "<@U2> review #42 <@U3>", "<@U2> review #0"} {
		if _, ok := p.request(p.Sender, "101.1", "101.1", text, p.Since); ok {
			t.Fatal(text)
		}
	}
}

type checkpointChat struct {
	chatRunner
	discussion string
	saved      result
}

func (c *checkpointChat) run(ctx context.Context, p Policy, j Job, accept func() error) (result, error) {
	if j.Phase == "running" {
		if c.discussion != j.discussion {
			return result{}, interrupted
		}
		return c.saved, accept()
	}
	c.discussion = j.discussion
	res, err := c.chatRunner.run(ctx, p, j, accept)
	c.saved = res
	return res, err
}

func TestMentionRecoversLostSlackResponse(t *testing.T) {
	f := setup()
	p := policy()
	worker := &checkpointChat{chatRunner: chatRunner{verdict: "ANSWER"}}
	root := message{User: p.Sender, Ts: "101.1", Text: "<@U2> handoff"}
	svc := service{p, "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		rows := []message{root}
		if req.URL.Path == "/api/conversations.replies" {
			for id := range f.Posts {
				rows = append(rows, message{User: p.Bot, Ts: "102.1", Thread: root.Ts, Text: worker.saved.Body + " [olympus:" + id + "]"})
			}
		}
		raw, _ := json.Marshal(map[string]any{"ok": true, "messages": rows})
		return response(string(raw)), nil
	})}}
	run := func() error {
		e := f.restart()
		e.worker = worker
		return e.receive(t.Context(), svc, mentionConfig{Since: "100.0"}, inbox{})
	}
	f.failure = "post"
	if err := run(); !errors.Is(err, uncertain) {
		t.Fatalf("expected lost response, got %v", err)
	}
	f.failure = ""
	state := f.restart()
	state.Mentions[root.Ts].Head = head // The old snapshot is no longer available.
	if err := state.save(); err != nil {
		t.Fatal(err)
	}
	root.Replies, root.LatestReply, root.Thread = 1, "102.1", root.Ts
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if worker.calls != 1 || len(f.Posts) != 1 || f.restart().Mentions[root.Ts].Phase != "complete" || strings.Join(f.events, ",") != "claim,post:101.1,close" {
		t.Fatal(worker.calls, f.events)
	}
}

func TestMentionRechecksSuppliedContext(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		changeAt, calls, posts int
		want                   error
	}{
		{"transfer before release", 2, 0, 0, ownership}, {"transfer before post", 3, 1, 0, ownership},
		{"edit before release", 2, 0, 0, changed},
		{"edit before publication", 3, 1, 0, changed},
		{"delete earlier reply", 3, 1, 0, changed},
		{"later unrelated reply", 3, 1, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup()
			e := f.restart()
			p := policy()
			worker := &chatRunner{verdict: "ANSWER"}
			e.worker = worker
			root := message{User: p.Sender, Ts: "101.1", Text: "handoff"}
			prior := message{User: p.Sender, Ts: "102.1", Thread: root.Ts, Text: "context"}
			ping := message{User: p.Sender, Ts: "103.1", Thread: root.Ts, Text: "<@U2> question"}
			reads := 0
			svc := service{p, "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				reads++
				rows := []message{root, prior, ping}
				if reads >= tc.changeAt {
					switch tc.name {
					case "transfer before release", "transfer before post":
						f.failure = "owner"
					case "delete earlier reply":
						rows = []message{root, ping}
					case "later unrelated reply":
						rows[0].LatestReply, rows[0].Replies = "104.1", 3
						rows = append(rows, message{User: p.Sender, Ts: "104.1", Thread: root.Ts, Text: "later"})
					default:
						rows[0].Text = "edited handoff"
					}
				}
				raw, _ := json.Marshal(map[string]any{"ok": true, "messages": rows})
				return response(string(raw)), nil
			})}}
			j := &Mention{Job: Job{Request: ping.Ts, Thread: root.Ts, Execution: "example", Phase: "waiting"}, Actor: ping.User}
			e.Mentions = map[string]*Mention{ping.Ts: j}
			if err := e.save(); err != nil {
				t.Fatal(err)
			}
			err := e.answer(t.Context(), svc, j, "")
			if !errors.Is(err, tc.want) || worker.calls != tc.calls || len(f.Posts) != tc.posts {
				t.Fatalf("err=%v calls=%d posts=%d", err, worker.calls, len(f.Posts))
			}
		})
	}
}

func TestMentionClaimCrashBeforeEdit(t *testing.T) {
	f := setup()
	e := f.restart()
	e.store = crashClaim{f}
	ping := message{User: "U1", Ts: "110.1", Text: "<@U2> handoff"}
	svc := service{policy(), "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		raw, _ := json.Marshal(map[string]any{"ok": true, "messages": []message{ping}})
		return response(string(raw)), nil
	})}}
	cfg := mentionConfig{Since: "100.0"}
	if err := e.receive(t.Context(), svc, cfg, inbox{}); !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	e = f.restart()
	if e.Mentions[ping.Ts].Phase != "starting" {
		t.Fatal("missing claim intent")
	}
	ping.Text = "withdrawn"
	if err := e.receive(t.Context(), svc, cfg, inbox{}); err != nil || e.Mentions[ping.Ts].Phase != "retired" || strings.Join(f.events, ",") != "claim,close" {
		t.Fatal(err, f.events)
	}
}

func TestMentionClaimDeletedReply(t *testing.T) {
	f := setup()
	e := f.restart()
	j := &Mention{Job: Job{Request: "102.1", Thread: "100.1", Phase: "starting"}, Actor: "U1"}
	svc := service{policy(), "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		return response(`{"ok":true,"messages":[{"ts":"100.1","user":"U1"}]}`), nil
	})}}
	if err := e.answer(t.Context(), svc, j, ""); err != nil || j.Phase != "retired" || strings.Join(f.events, ",") != "close" {
		t.Fatal(err, f.events)
	}
}

func TestVerifiedMentionNeedsNoSlackRead(t *testing.T) {
	for _, phase := range []string{"running", "verified"} {
		f := setup()
		e := f.restart()
		e.Mentions = map[string]*Mention{"101.1": {Job: Job{Request: "101.1", Thread: "100.1", Execution: "delivered", Verdict: "ANSWER", Phase: phase}}}
		e.Writes[key("delivered", "reply")] = "sent"
		if err := e.save(); err != nil {
			t.Fatal(err)
		}
		e = f.restart()
		if err := e.answer(t.Context(), service{Policy: policy()}, e.Mentions["101.1"], ""); err != nil || f.restart().Mentions["101.1"].Phase != "complete" || strings.Join(f.events, ",") != "close" {
			t.Fatal(err, f.events)
		}
	}

}

func TestWorkerWaitRoutesWithoutReleasingAnotherWorker(t *testing.T) {
	f := setup()
	e := f.restart()
	p := policy()
	ping := message{Ts: "101.1", User: p.Sender, Text: "<@U2> Please review " + p.url(42) + " " + head}
	chat := message{Ts: "102.1", User: p.Sender, Text: "<@U2> handoff"}
	svc := service{p, "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		rows := []message{ping, chat}
		if ts := req.URL.Query().Get("ts"); ts == ping.Ts {
			rows = rows[:1]
		} else if ts == chat.Ts {
			rows = rows[1:]
		}
		raw, _ := json.Marshal(map[string]any{"ok": true, "messages": rows})
		return response(string(raw)), nil
	})}}
	in, out := io.Pipe()
	defer in.Close()
	defer out.Close()
	wake := make(chan struct{}, 1)
	wake <- struct{}{}
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	go func() { <-ctx.Done(); out.Close() }()
	intake := workerIntake{incoming: wake, wake: func(context.Context) <-chan struct{} { return nil }, route: func(pass context.Context) error {
		if err := e.receive(pass, svc, mentionConfig{Since: "100.0"}, inbox{}); err != nil {
			t.Fatal(err)
		}
		if len(f.restart().Receipts) != 1 || len(f.events) != 0 || e.Mentions[chat.Ts].Phase != "waiting" {
			t.Fatal(e.Mentions, f.events)
		}
		return json.NewEncoder(out).Encode(result{"APPROVE", "checked"})
	}}
	var r result
	if err := readWorkerResult(context.WithValue(ctx, intakeKey{}, intake), json.NewDecoder(in), &r); err != nil || !r.valid() {
		t.Fatal(err, r)
	}
}
func TestMissingQueuedReplyRetires(t *testing.T) {
	f := setup()
	e := f.restart()
	p := policy()
	svc := service{p, "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		return response(`{"ok":true,"messages":[{"ts":"101.1","user":"U1","text":"root"}]}`), nil
	})}}
	j := &Mention{Job: Job{Request: "102.1", Thread: "101.1", Phase: "waiting"}, Actor: p.Sender}
	if err := e.answer(t.Context(), svc, j, ""); err != nil || j.Phase != "retired" || len(f.events) != 0 {
		t.Fatal(err, j, f.events)
	}
}
