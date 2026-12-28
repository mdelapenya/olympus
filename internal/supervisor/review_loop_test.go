package supervisor

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestOperatorLoop(t *testing.T) {
	for _, test := range []string{"new", "legacy", "changed operator", "edited", "other author", "reassigned", "wrong sender", "ambiguous", "revoked", "next head"} {
		t.Run(test, func(t *testing.T) {
			p, _ := sessionFixture()
			c := &reviewEnrollment{Operator: Candidate{"lead[bot]", "U4"}, Since: "9.0"}
			msg := message{User: "U4", Ts: "110.1", Text: "<@U2> Please re-enter the reviewer loop for <" + p.url(1) + ">. Follow up with the author."}
			if test == "ambiguous" {
				msg.Text += " Also #2"
			}
			if test == "wrong sender" {
				msg.User = "U5"
			}
			if test == "wrong sender" || test == "ambiguous" {
				if c.operatorPing(p, msg) != 0 {
					t.Fatal("invalid ping accepted")
				}
				return
			}
			author, reviewer, operator, revision := "writer", "reader", "lead", head
			svc := service{Policy: p, github: "guest", reader: "guest", bot: "guest", client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/api/conversations.history", "/api/conversations.replies":
					b, _ := json.Marshal(map[string]any{"ok": true, "messages": []message{msg}})
					return response(string(b)), nil
				case "/repos/sample/service/pulls/1":
					return response(fmt.Sprintf(`{"number":1,"state":"open","changed_files":1,"user":{"login":%q},"head":{"sha":%q},"base":{"sha":%q},"body":"Reviewers: @%s\nOperator: @%s"}`, author, revision, base, reviewer, operator)), nil
				}
				t.Fatal(req.URL)
				return nil, invalid
			})}}
			f := setup()
			e := f.restart()
			e.Policy = p
			e.native = c
			cfg := mentionConfig{Since: "9.0", Senders: []string{"U4"}}
			if test == "legacy" {
				id := key("mention", p.Workspace, p.Channel, p.Bot, msg.Ts)
				m := &Mention{Job: Job{Request: msg.Ts, Thread: msg.Ts, Execution: id, Bead: "review-" + id, Phase: legacyHumanPhase, Verdict: "HANDOFF"}, Actor: msg.User, Digest: key(msg.User, msg.Text)}
				e.Mentions = map[string]*Mention{msg.Ts: m}
				e.Writes[key(id, "reply")] = "sent"
				c.RecoverMention = msg.Ts
			}
			for range 2 {
				if err := e.receive(t.Context(), svc, cfg, inbox{}); err != nil {
					t.Fatal(err)
				}
			}
			r := e.Receipts[p.Workspace+"/"+p.Channel+"/"+msg.Ts]
			m := e.nativeRequest(r)
			if m == nil || m.Operator != "lead[bot]" || r.PR != 1 || len(f.Posts) > 0 {
				t.Fatal(m, r, f.events)
			}
			if test == "legacy" && (len(f.events) != 1 || f.events[0] != "close") {
				t.Fatal(f.events)
			}
			switch test {
			case "changed operator":
				operator = "other"
			case "edited":
				msg.Text += "!"
			case "other author":
				author = "stranger"
			case "reassigned":
				reviewer = "other"
			case "revoked":
				c.Operator = Candidate{}
			case "next head":
				revision = base
			}
			got, err := svc.reviewEvidence(t.Context(), r, m, c)
			ok := test == "new" || test == "legacy" || test == "next head"
			if err != nil || (got.Number == 1) != ok || ok && got.Head != revision {
				t.Fatal(got, err)
			}
		})
	}
}
func TestFollowUpDecision(t *testing.T) {
	rows := make([]feedback, 3)
	for i := range rows {
		rows[i].User.Login = "reader"
		rows[i].ID = int64(i + 1)
		rows[i].Commit = head
		rows[i].State = "APPROVED"
	}
	rows[1].State = "CHANGES_REQUESTED"
	rows[2].Commit = base
	if currentDecision(rows, "reader", head) != "CHANGES_REQUESTED" || currentDecision(rows, "someone", head) != "" {
		t.Fatal(rows)
	}
	rows[2].Commit = head
	if currentDecision(rows, "reader", head) != "APPROVED" {
		t.Fatal(rows)
	}
}
