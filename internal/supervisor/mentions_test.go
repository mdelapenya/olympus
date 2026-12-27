package supervisor

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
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
			ping := message{User: "U1", Ts: "110.1", Text: "<@U2> please take over", Thread: "103.1"}
			svc := service{p, "", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				var messages []message
				switch req.URL.Path {
				case "/api/conversations.history":
					messages = []message{root, {Ts: "107.1", User: p.Bot, Text: "<@U2> self"}, {Ts: "108.1", User: "other", Text: "<@U2> wrong"}, {Ts: "109.1", User: "U1", Text: "<@U2> <@U3> ambiguous"}}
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
				want := "waiting-for-human"
				if verdict == "ANSWER" {
					want = "complete"
				}
				if len(e.Mentions) != 1 || e.Mentions[ping.Ts].Phase != want || len(e.Jobs) != 0 || len(f.Posts) != 1 || worker.calls != 1 || strings.Contains(string(f.disk), "please take over") {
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
	if worker.calls != 1 || lookups != 7 || len(f.Posts) != 1 {
		t.Fatal(worker.calls, lookups, f.events)
	}
}
