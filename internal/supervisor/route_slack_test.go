package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func routeSlackFixture(t *testing.T, x *slackReviewFixture, history func() []message, replies func(string) []message) {
	t.Helper()
	transport := x.svc.client.Transport
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		var messages []message
		switch req.URL.Path {
		case "/api/conversations.history":
			messages = history()
		case "/api/conversations.replies":
			messages = replies(req.URL.Query().Get("ts"))
		default:
			return transport.RoundTrip(req)
		}
		rows := make([]any, 0, len(messages))
		for _, m := range messages {
			var count *int
			if m.ReplyCountKnown {
				count = &m.Replies
			}
			rows = append(rows, struct {
				message
				ReplyCount *int                 `json:"reply_count,omitempty"`
				Edited     *struct{ Ts string } `json:"edited,omitempty"`
			}{m, count, followupTestEdit(m.EditTS)})
		}
		body, err := json.Marshal(map[string]any{"ok": true, "messages": rows})
		return response(string(body)), err
	})
}

func routeRuntimeMarker(t *testing.T, x *slackReviewFixture, marker string) {
	t.Helper()
	path := filepath.Join(x.f.dir, "sbx")
	script, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	withArguments := strings.ReplaceAll(string(script), `echo ran >> "$HOME/calls"`, `printf 'ran %s\n' "$*" >> "$HOME/calls"`)
	withMarker := strings.ReplaceAll(withArguments, `"text":"OLYMPUS COMPLETE"`, `"text":"`+marker+`"`)
	if err := os.WriteFile(path, []byte(withMarker), 0700); err != nil {
		t.Fatal(err)
	}
}

func routeRecipient(m assignment.MemberKey, p Policy, input message) reconstore.Recipient {
	return assignmentRecipient(slackReviewEvent(m, slackSource(p, input)))
}

func TestRouteSlackProvisionalAssociation(t *testing.T) {
	for _, via := range []string{"history", "socket"} {
		t.Run(via, func(t *testing.T) {
			rt, x, writer, reopen := followupFixture(t)
			routeRuntimeMarker(t, x, "OLYMPUS WAITING")
			member := rt.owner.member(x.Policy.Handle)
			root := message{Ts: "90.1", User: "U1", Text: "Planning context", ReplyCountKnown: true, Replies: 2}
			origin := message{Ts: "100.1", Thread: root.Ts, User: "U1", Text: x.text}
			reply := message{Thread: root.Ts, User: "U1", Text: "<@U2> I clarified the behavior."}
			originRec := routeRecipient(member, x.Policy, origin)
			originID := originRec.Key().ID
			for n := 0; ; n++ {
				reply.Ts = fmt.Sprintf("%d.2", 101+n)
				id := routeRecipient(member, x.Policy, reply).Key().ID
				if bytes.Compare(id[:], originID[:]) < 0 {
					break
				}
			}
			root.LatestReply = reply.Ts
			replyRec := routeRecipient(member, x.Policy, reply)
			ordinary := message{Ts: "301.1", User: "U1", Text: "<@U2> Good morning."}
			unrelated := []message{ordinary}
			for n := 0; len(unrelated) < 9; n++ {
				m := message{Ts: fmt.Sprintf("%d.1", 302+n), User: "U9", Text: "<@U2> Other context"}
				id := routeRecipient(member, x.Policy, m).Key().ID
				if bytes.Compare(id[:], originID[:]) < 0 {
					unrelated = append(unrelated, m)
				}
			}
			routeSlackFixture(t, x, func() []message {
				if via == "socket" {
					return nil
				}
				return append([]message{root}, unrelated...)
			}, func(anchor string) []message {
				if anchor == root.Ts {
					return []message{root, origin, reply}
				}
				for _, m := range unrelated {
					if m.Ts == anchor {
						return []message{m}
					}
				}
				return nil
			})
			originalTransport := x.svc.client.Transport
			outage := true
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if outage && req.URL.Path == "/repos/sample/service/pulls/31" {
					return nil, unavailable
				}
				return originalTransport.RoundTrip(req)
			})
			ctx := context.WithValue(t.Context(), slackEnrollmentContext{}, x.f.config)
			ingest := func(revision string, inputs []message) {
				t.Helper()
				box := inbox{Revision: strings.Repeat(revision, 64), Connected: true}
				for _, m := range inputs {
					box.Refs = append(box.Refs, struct{ Channel, Ts, Thread, User string }{x.Policy.Channel, m.Ts, rootOf(m), m.User})
				}
				raw, err := json.Marshal(box)
				if err != nil {
					t.Fatal(err)
				}
				if err := rt.acceptSocket(ctx, rt.slackEngine(x.f), x.svc, x.f.config, raw); err != nil {
					t.Fatal(err)
				}
			}
			if via == "socket" {
				// The provider can return an earlier request the snapshot omitted.
				ingest("a", append([]message{reply}, unrelated...))
			}
			for pass := range 2 {
				if err := rt.slackPass(ctx, x.f); err != nil && !errors.Is(err, unavailable) {
					t.Fatal(err)
				}
				if via == "history" && pass == 0 {
					got, _ := writer.state.Records[originRec.Key()].Value.(reconstore.Recipient)
					if got.Reason != "pending-slack-classification" {
						t.Fatalf("origin was processed inside the first eight recipients: %+v", got)
					}
				}
			}
			if got, _ := writer.state.Records[replyRec.Key()].Value.(reconstore.Recipient); got.State != assignment.EventPending {
				t.Fatalf("reply did not get provisional disposition: %+v", got)
			}
			for range 2 {
				_ = rt.executeMember(ctx, x.f)
			}
			log := followupStarts(t, x, 1)
			if !strings.Contains(log, "exact Slack request "+ordinary.Ts) || strings.Contains(log, "exact Slack request "+reply.Ts) {
				t.Fatalf("busy thread affected unrelated release: %s", log)
			}
			if via == "socket" {
				if _, exists := writer.state.Records[originRec.Key()]; exists {
					t.Fatal("omitted origin was captured")
				}
				ingest("b", []message{reply, origin})
			}
			outage = false
			rt = reopen()
			for range 3 {
				if err := rt.slackPass(ctx, x.f); err != nil {
					t.Fatal(err)
				}
			}
			for range 3 {
				if err := rt.executeMember(ctx, x.f); err != nil {
					t.Fatal(err)
				}
			}
			row := followupRow(t, writer)
			log = followupStarts(t, x, 3)
			ref := slackReviewEvent(member, slackSource(x.Policy, reply))
			if strings.Count(log, "exact Slack follow-up "+reply.Ts) != 1 || row.Events[ref].State != assignment.EventDelivered ||
				strings.Contains(log, "exact Slack request "+reply.Ts) {
				t.Fatalf("reply did not resume the exact review: starts=%s, event=%+v", log, row.Events[ref])
			}
		})
	}
}

func TestRouteBoundLinkedAuthorUsesIndependentSlackOrigin(t *testing.T) {
	member := assignment.MemberKey{Installation: "fixture", Member: "writer"}
	thread := assignment.ThreadKey{Member: member, Workspace: "T1", Channel: "C1", Root: "100.1"}
	k := assignment.AssignmentKey{Member: member, Role: assignment.Author, Phase: assignment.Implementation,
		Target: assignment.Subject{Kind: assignment.Issue, Number: 1, Repo: assignment.RepoKey{Host: "github.com", ID: 10}}}
	source := assignment.SlackKey{Workspace: "T1", Channel: "C1", RootTS: "100.1", MessageTS: "101.1"}
	row := assignment.Assignment{Key: k, SlackAuthority: assignment.EventRef{Recipient: assignment.RecipientKey{Member: member,
		Source: assignment.SourceKey{Slack: source}}, Revision: assignment.Digest{1}}}
	state := reconstore.State{State: assignment.State{Assignments: map[assignment.AssignmentKey]assignment.Assignment{k: row}}}
	if !threadBoundToIssue(state, thread) {
		t.Fatal("linked author's independent Slack source did not fence generic work")
	}
	thread.Root = "102.1"
	if threadBoundToIssue(state, thread) {
		t.Fatal("an unrelated Slack thread inherited a linked author binding")
	}
}
