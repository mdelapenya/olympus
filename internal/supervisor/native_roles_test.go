package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

func TestNativeRoleStockIssueAuthor(t *testing.T) {
	for _, phase := range []assignment.Phase{assignment.Implementation, assignment.Plan} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := t.Context()
			writer := newReconciliationFixtureWriter()
			rt, x := runtimeFixture(t, writer, "active")
			g := SessionGrant{Repo: x.Policy.Repo, Member: x.Policy.Handle, Role: "author", Phase: string(phase),
				Workdir: "/work", TeamDir: "/team", Head: base, Sender: "U1", Request: slackReviewTS, Issue: 7, Scope: "team"}
			x.write("session.json", g)
			nativeRoleCheckoutFixture(t, x.f.dir)
			x.text = "<@U2> Please continue issue #7"
			initial := message{Ts: slackReviewTS, User: "U1", Text: x.text}
			follow := message{Ts: "102.2", User: "U1", Thread: slackReviewTS, Text: "<@U2> Can you follow up on the details above?"}
			var showFollowup bool
			transport := x.svc.client.Transport
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/api/conversations.replies":
					rows := []message{initial}
					if showFollowup {
						rows = append(rows, follow)
					}
					raw, err := json.Marshal(map[string]any{"ok": true, "messages": rows})
					return response(string(raw)), err
				case "/repos/sample/service/issues/7":
					return response(`{"number":7,"state":"open","labels":[{"name":"owner:reader"}]}`), nil
				case "/repos/sample/service/git/ref/heads/main":
					return response(fmt.Sprintf(`{"object":{"sha":%q}}`, base)), nil
				case "/repos/sample/service/pulls":
					return response(`[]`), nil
				default:
					return transport.RoundTrip(req)
				}
			})
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := rt.executeMember(ctx, x.f); err != nil {
					t.Fatal(err)
				}
			}
			k := assignment.AssignmentKey{Member: rt.owner.member(x.Policy.Handle), Role: assignment.Author, Phase: phase,
				Target: assignment.Subject{Repo: rt.config.Repositories[x.Policy.Repo], Kind: assignment.Issue, Number: 7}}
			row := writer.state.Assignments[k]
			raw, _ := os.ReadFile(filepath.Join(x.f.dir, "calls"))
			if strings.Count(string(raw), "ran") != 1 || row.Events[row.Authority].State != assignment.EventDelivered ||
				row.Turn == assignment.TurnFinished {
				t.Fatalf("expected one launch and exact delivery without role credit, calls=%q row=%+v", raw, row)
			}
			showFollowup = true
			rec, err := rt.slackEngine(x.f).captureSlack(ctx, x.svc, follow)
			if err != nil {
				t.Fatal(err)
			}
			if matched, err := rt.admitSelectedRole(ctx, x.f, x.svc, follow, rec); !matched || err != nil {
				t.Fatalf("retained thread accepted=%t: %v", matched, err)
			}
			if err := rt.executeMember(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			current := writer.state.Assignments[k]
			followRef := slackReviewEvent(k.Member, slackSource(x.Policy, follow))
			raw, _ = os.ReadFile(filepath.Join(x.f.dir, "calls"))
			if current.Authority != row.Authority || current.Events[followRef].State != assignment.EventDelivered ||
				strings.Count(string(raw), "ran") != 2 {
				t.Fatalf("expected one exact retained-issue follow-up, calls=%q row=%+v", raw, current)
			}
		})
	}
}

func TestNativeRoleStockThreadWithoutForge(t *testing.T) {
	ctx := t.Context()
	writer := newReconciliationFixtureWriter()
	rt, x := runtimeFixture(t, writer, "active")
	x.native.EventsSince = "100.1"
	x.write("review-sessions.json", x.native)
	x.write("mentions.json", mentionConfig{Since: "2.0", Senders: []string{"U5"}})
	root := message{Ts: slackReviewTS, User: "U1", Text: "<@U2> Please look into this with me"}
	reply := message{Ts: "103.1", Thread: slackReviewTS, User: "U1", Text: "<@U2> Continue on this point"}
	conversation := message{Ts: "104.1", User: "U5", Text: "<@U2> Hello", Replies: 0}
	path := filepath.Join(x.f.dir, "sbx")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(string(raw), `"text":"OLYMPUS COMPLETE"`, `"text":"OLYMPUS WAITING"`)
	script = strings.Replace(script, " echo ran", ` printf '%s\n' "$*" >> "$HOME/args"
 echo ran`, 1)
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var includeReply bool
	transport := x.svc.client.Transport
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if !strings.HasPrefix(req.URL.Path, "/api/") {
			t.Fatalf("unbound thread read from forge: %s", req.URL.Path)
		}
		switch req.URL.Path {
		case "/api/conversations.history", "/api/conversations.replies":
			rows := []message{root}
			if req.URL.Query().Get("ts") == conversation.Ts {
				rows = []message{conversation}
			} else if includeReply {
				head := root
				head.Replies, head.LatestReply = 1, reply.Ts
				rows = []message{head, reply}
				if req.URL.Path == "/api/conversations.history" {
					rows = []message{conversation, head}
				}
			}
			encoded, err := json.Marshal(map[string]any{"ok": true, "messages": rows})
			return response(string(encoded)), err
		default:
			return transport.RoundTrip(req)
		}
	})
	if err := rt.slackPass(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	if err := rt.executeMember(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	includeReply = true
	for range 2 {
		if err := rt.slackPass(ctx, x.f); err != nil {
			t.Fatal(err)
		}
		if err := rt.executeMember(ctx, x.f); err != nil && !errors.Is(err, errSlackRoleProof) {
			t.Fatal(err)
		}
	}
	calls, _ := os.ReadFile(filepath.Join(x.f.dir, "calls"))
	arguments, _ := os.ReadFile(filepath.Join(x.f.dir, "args"))
	if strings.Count(string(calls), "ran") != 2 || strings.Count(string(arguments), "resume --json "+nativeID) != 1 ||
		!strings.Contains(string(arguments), "Slack request "+reply.Ts) || len(writer.state.Assignments) != 0 {
		t.Fatalf("expected one native start and one exact resume, calls=%q args=%q assignments=%d", calls, arguments, len(writer.state.Assignments))
	}
}
func nativeRoleCheckoutFixture(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, "sbx")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	probe := `exec)
 case "$*" in
 *'head=$(git rev-parse HEAD)'*) printf '%s\n' 11111111-2222-4333-8444-555555555555 ` + base + ` ;;
 *) echo 11111111-2222-4333-8444-555555555555 ;;
 esac ;;`
	script := strings.Replace(string(raw), "exec) echo 11111111-2222-4333-8444-555555555555 ;;", probe, 1)
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
}
