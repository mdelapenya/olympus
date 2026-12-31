package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (rt roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req) }
func response(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
}

func TestReconcilePages(t *testing.T) {
	for _, fail := range []string{"", "identity", "denied", "partial", "rate"} {
		t.Run("scan-"+fail, func(t *testing.T) {
			p := policy()
			var calls []string
			client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				path := req.URL.Path
				calls = append(calls, path)
				switch path {
				case "/graphql":
					return response(`{"data":{"viewer":{"login":"reader"}}}`), nil
				case "/api/auth.test":
					if fail == "identity" {
						return response(`{"ok":true,"team_id":"T2","user_id":"U2"}`), nil
					}
					return response(`{"ok":true,"team_id":"T1","user_id":"U2"}`), nil
				case "/api/conversations.history":
					if req.URL.Query().Get("cursor") == "" {
						return response(`{"ok":true,"messages":[],"response_metadata":{"next_cursor":"more"}}`), nil
					}
					return response(`{"ok":true,"messages":[{"ts":"10.1","reply_count":1,"user":"U1"}]}`), nil
				case "/api/conversations.replies":
					if fail == "denied" {
						return response(`{"ok":false}`), nil
					}
					if fail == "partial" {
						return response(`{"ok":true,"messages":[],"has_more":true}`), nil
					}
					if fail == "rate" {
						r := response("")
						r.StatusCode = 429
						return r, nil
					}
					if req.URL.Query().Get("cursor") == "" {
						return response(`{"ok":true,"messages":[],"response_metadata":{"next_cursor":"later"}}`), nil
					}
					return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"11.2","thread_ts":"10.1","user":"U1","text":"to: reader <@U2> <%s> %s"}]}`, p.url(1), head)), nil
				case "/repos/sample/service/issues/1/comments":
					return response("[]"), nil
				case "/repos/sample/service/pulls/1":
					return response(fmt.Sprintf(`{"number":1,"changed_files":1,"state":"open","user":{"login":"writer"},"body":"Reviewers: @reader","head":{"sha":"%s"},"base":{"sha":"%s"}}`, head, base)), nil
				case "/repos/sample/service/pulls":
					return response(fmt.Sprintf(`[{"number":1,"state":"open","user":{"login":"writer"},"body":"Reviewers: @reader","head":{"sha":"%s"},"base":{"sha":"%s"}}]`, head, base)), nil
				default:
					t.Fatal(path)
					return nil, unavailable
				}
			})}
			svc := service{p, "github", "bot", "history", client}
			state := &Journal{}
			snap, err := svc.scan(context.Background(), state)
			if fail != "" && fail != "identity" {
				if err != nil || len(state.Backlog.Retry) != 1 || state.Backlog.Retry[0] != "10.1" || len(snap.Requests) != 0 {
					t.Fatal(err, state.Backlog, snap.Requests)
				}
				return
			}
			if fail == "identity" {
				if err == nil {
					t.Fatal(fail)
				}
				return
			}
			if err != nil || !snap.Pulls[1].Assigned || snap.Requests["T1/C1/11.2"].Thread != "10.1" {
				t.Fatal(err, calls, snap)
			}
		})
	}
}

func TestReviewEvidence(t *testing.T) {
	p := policy()
	id := key("test")
	svc := service{Policy: p, github: "github", client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method == "POST" {
			var body map[string]string
			if json.NewDecoder(req.Body).Decode(&body) != nil || body["commit_id"] != head || body["event"] != "APPROVE" || !strings.Contains(body["body"], id) {
				t.Fatal(body)
			}
			return response(`{"id":42}`), nil
		}
		return response(fmt.Sprintf(`[{"id":42,"user":{"login":"reader"},"commit_id":"%s","state":"APPROVED","body":"ok [olympus:%s]","html_url":"%s#pullrequestreview-42"}]`, head, id, p.url(1))), nil
	})}}
	j := Job{Execution: id, Pull: Pull{Number: 1, Head: head}}
	if err := svc.publish(t.Context(), j, result{"APPROVE", "Verified"}); err != nil {
		t.Fatal(err)
	}
	snap := Snapshot{Reviews: map[string]Review{}}
	if err := svc.reviews(t.Context(), Pull{Number: 2, Head: head}, snap); err != nil || len(snap.Reviews) != 1 || snap.Reviews[evidenceKey(2, id)].Head != "" {
		t.Fatal(err, snap)
	}
	if err := svc.reviews(t.Context(), j.Pull, snap); err != nil || snap.Reviews[evidenceKey(1, id)].Head != head {
		t.Fatal(err, snap)
	}
	if err := svc.reviews(t.Context(), j.Pull, snap); err != nil || snap.Reviews[evidenceKey(1, id)].Head != "" {
		t.Fatal("duplicate accepted", err)
	}
}

func TestReviewerHeader(t *testing.T) {
	svc := service{Policy: policy()}
	svc.Reviewer = "reader[bot]"
	var pr remotePR
	pr.Number = 1
	pr.State = "open"
	pr.User.Login = "writer"
	pr.Head.SHA = head
	pr.Base.SHA = base
	for body, want := range map[string]bool{
		"Channel: team\r\nIssue: #1\r\nReviewers: @other, @Reader": true,
		"Revisoras: @reader":                                    true,
		"Reviewers: @reader-other":                              false,
		"Reviewers: @other\nReviewers: @reader":                 false,
		"Channel: team\nIssue: #1\nSummary\nReviewers: @reader": false,
	} {
		pr.Body = body
		if got, err := svc.convert(pr); err != nil || got.Assigned != want {
			t.Fatal(body, got, err)
		}
	}
}

func TestFocusUnderSlackBacklog(t *testing.T) {
	p := policy()
	current := Pull{Number: 1, Author: p.Author, Head: head, Base: base, Open: true, Assigned: true}
	state := &Journal{Jobs: map[int]*Job{}}
	history, replies := 0, 0
	active := false
	request := message{User: p.Sender, Ts: "584.1", Text: "to: reader <@U2> " + p.url(1) + " " + head}
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		var data any
		switch req.URL.Path {
		case "/graphql":
			return response(`{"data":{"viewer":{"login":"reader"}}}`), nil
		case "/api/auth.test":
			return response(`{"ok":true,"team_id":"T1","user_id":"U2"}`), nil
		case "/repos/sample/service/pulls":
			if !active {
				return response("[]"), nil
			}
			return response(fmt.Sprintf(`[{"number":1,"state":"open","user":{"login":"writer"},"body":"Reviewers: @reader","head":{"sha":"%s"},"base":{"sha":"%s"}}]`, head, base)), nil
		case "/repos/sample/service/pulls/1":
			return response(fmt.Sprintf(`{"number":1,"changed_files":1,"state":"open","user":{"login":"writer"},"body":"Reviewers: @reader","head":{"sha":"%s"},"base":{"sha":"%s"}}`, head, base)), nil
		case "/repos/sample/service/issues/1/comments":
			return response("[]"), nil
		case "/api/conversations.history":
			history++
			var messages []message
			start := 1000 - (history-1)*100
			for n := start; n > max(583, start-100); n-- {
				m := message{Ts: fmt.Sprintf("%d.1", n), User: "U9", Text: "to: reader <@U2> " + p.url(1) + " " + head, Replies: 1}
				if n == 584 {
					m = request
				}
				messages = append(messages, m)
			}
			cursor := ""
			if history < 5 {
				cursor = fmt.Sprint(history)
			}
			data = map[string]any{"ok": true, "messages": messages, "response_metadata": map[string]string{"next_cursor": cursor}}
		case "/api/conversations.replies":
			if req.URL.Query().Get("ts") != request.Ts {
				t.Fatal("unrelated thread fetched")
			}
			replies++
			data = map[string]any{"ok": true, "messages": []message{request}}
		default:
			t.Fatal(req.URL.Path)
		}
		raw, _ := json.Marshal(data)
		return response(string(raw)), nil
	})}
	svc := service{p, "github", "bot", "history", client}
	if _, err := svc.scan(t.Context(), state); err != nil || history != 0 {
		t.Fatal(err, history)
	}
	active = true
	snap, err := svc.scan(t.Context(), state)
	if err != nil || history != 5 || replies != 0 || len(snap.Requests) != 1 {
		t.Fatal(err, history, replies, len(snap.Requests))
	}
	j := &Job{Pull: current, Thread: request.Ts, Phase: "running"}
	for range 2 {
		if verified, err := svc.confirm(t.Context(), j); err != nil || len(verified.Requests) != 1 {
			t.Fatal(err)
		}
	}
	j.Phase = "complete"
	state.Jobs[1] = j
	if _, err = svc.scan(t.Context(), state); err != nil || history != 5 || replies != 2 {
		t.Fatal(err, history, replies)
	}

	// After retirement the daemon revalidates only the new request.
	j.Phase, j.Thread, j.Request, j.RetiredAt = "retired", "101.1", "T1/C1/101.1", time.Unix(500, 0).UTC()
	state.feed = &subscription{}
	state.Receipts = snap.Requests
	state.Receipts[j.Request] = Receipt{ID: j.Request, PR: 1, Thread: j.Thread, Head: head, Actor: p.Sender}
	if live, err := svc.scan(t.Context(), state); err != nil || len(live.Requests) != 1 || history != 5 || replies != 3 {
		t.Fatal(err, live, history, replies)
	}
	svc.NewPRsOnly = true
	if live, err := svc.scan(t.Context(), state); err != nil || len(live.Pulls) != 0 || replies != 3 {
		t.Fatal(err, live, replies)
	}
}

func TestThreadRecoveryResumes(t *testing.T) {
	p := policy()
	history, replies := 0, 0
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "history") {
			history++
			var messages []message
			for n := 10; n > 0; n-- {
				messages = append(messages, message{Ts: fmt.Sprintf("%d.1", n), Replies: 1})
			}
			raw, _ := json.Marshal(map[string]any{"ok": true, "messages": messages})
			return response(string(raw)), nil
		}
		replies++
		if req.URL.Query().Get("ts") != fmt.Sprintf("%d.1", 11-replies) {
			t.Fatal("replayed unrelated thread")
		}
		if replies == 6 {
			return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"11.2","thread_ts":"5.1","user":"U1","text":"to: reader <@U2> <%s> %s"}]}`, p.url(1), head)), nil
		}
		return response(`{"ok":true,"messages":[]}`), nil
	})}
	svc := service{p, "github", "bot", "history", client}
	snap := newSnapshot()
	snap.Pulls[1] = setup().Pulls[1]
	state := Journal{}
	if err := svc.routeSlack(t.Context(), &state, snap); err != nil || replies != 4 || len(state.Backlog.Threads) != 6 {
		t.Fatal(err, replies, state.Backlog)
	}
	raw, _ := json.Marshal(state)
	var restored Journal
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if err := svc.routeSlack(t.Context(), &restored, snap); err != nil || history != 2 || replies != 6 || len(snap.Requests) != 1 || restored.Backlog.pending() {
		t.Fatal(err, history, replies, restored.Backlog)
	}
}

func TestRecoverRequestThreadFromMarker(t *testing.T) {
	f := setup()
	e := f.restart()
	d := &Delivery{ID: "task", PR: 1, Head: head}
	id := key(d.ID, "request")
	e.Writes[id] = "posting"
	client := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/conversations.history" {
			t.Fatal(req.URL.Path)
		}
		return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"10.1","user":"U9","text":"[olympus:%s]"},{"ts":"9.1","reply_count":417,"user":"U1","text":"to: reader <@U2> %s %s [olympus:%s]"}]}`, id, e.Policy.url(1), head, id)), nil
	})}
	c := coordinator{engine: e, api: service{e.Policy, "writer", "U1", "history", client}}
	if err := c.notice(t.Context(), d, "request", ""); err != nil || d.Thread != "9.1" || e.Writes[id] != "sent" {
		t.Fatal(err, d)
	}
}

func TestFeedbackChronology(t *testing.T) {
	const before = "2026-01-02T09:00:00Z"
	const approval = "2026-01-02T10:00:00Z"
	const after = "2026-01-02T11:00:00Z"
	for _, tc := range []struct{ name, submitted, created, updated, want string }{
		{"older fix", approval, before, "", "APPROVED"},
		{"newer fix", approval, after, "", "CHANGES_REQUESTED"},
		{"edited fix", approval, before, after, "CHANGES_REQUESTED"},
		{"tie", approval, approval, "", ""},
		{"missing review time", "", before, "", ""},
		{"missing fix time", approval, "", "", ""},
		{"invalid edit order", approval, after, before, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := policy()
			s := service{Policy: p, github: "reader", client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				row := map[string]any{"user": map[string]string{"login": p.Reviewer}}
				if strings.HasSuffix(req.URL.Path, "/reviews") {
					row["id"], row["state"], row["commit_id"], row["html_url"] = 1, "APPROVED", head, p.url(1)+"#pullrequestreview-1"
					if tc.submitted != "" {
						row["submitted_at"] = tc.submitted
					}
				} else {
					row["id"], row["body"], row["html_url"] = 22, "/olympus fix "+head+"\nPlease revise", p.url(1)+"#issuecomment-22"
					if tc.created != "" {
						row["created_at"] = tc.created
					}
					if tc.updated != "" {
						row["updated_at"] = tc.updated
					}
				}
				data, _ := json.Marshal([]any{row})
				return response(string(data)), nil
			})}}
			got, err := s.feedback(t.Context(), &Delivery{PR: 1, Head: head})
			if got.State != tc.want || (err != nil) != (tc.want == "") {
				t.Fatal(got, err)
			}
		})
	}
}

func TestKnownThreadFailureIsolatesReview(t *testing.T) {
	for _, source := range []string{"running", "receipt", "detail", "discussion", "verdict"} {
		t.Run(source, func(t *testing.T) {
			f := setup()
			e := f.restart()
			if source == "verdict" {
				e.Jobs[1] = &Job{Pull: f.Pulls[1], Phase: "publishing", Thread: "10.1"}
			} else if source == "running" {
				e.Jobs[1] = &Job{Pull: f.Pulls[1], Phase: "running", Thread: "10.1"}
			} else {
				e.Receipts["T1/C1/10.1"] = Receipt{ID: "T1/C1/10.1", Thread: "10.1", PR: 1, Actor: "U1", Head: head}
			}
			e.Receipts["T1/C1/20.1"] = Receipt{ID: "T1/C1/20.1", Thread: "20.1", PR: 2, Actor: "U1", Head: head}
			e.feed = &subscription{}
			pr := func(n int) string {
				return fmt.Sprintf(`{"number":%d,"changed_files":1,"state":"open","user":{"login":"writer"},"body":"Reviewers: @reader","head":{"sha":"%s"},"base":{"sha":"%s"}}`, n, head, base)
			}
			published := 0
			e.source = service{policy(), "github", "bot", "bot", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/graphql":
					return response(`{"data":{"viewer":{"login":"reader"}}}`), nil
				case "/api/auth.test":
					return response(`{"ok":true,"team_id":"T1","user_id":"U2"}`), nil
				case "/repos/sample/service/pulls":
					return response("[" + pr(1) + "," + pr(2) + "]"), nil
				case "/repos/sample/service/pulls/1/reviews":
					return nil, unavailable
				case "/repos/sample/service/pulls/1":
					if source == "detail" {
						return nil, unavailable
					}
					return response(pr(1)), nil
				case "/repos/sample/service/pulls/2":
					return response(pr(2)), nil
				case "/repos/sample/service/issues/1/comments", "/repos/sample/service/issues/2/comments":
					if source == "discussion" && strings.Contains(req.URL.Path, "/1/") {
						return nil, unavailable
					}
					return response("[]"), nil
				case "/api/conversations.replies":
					if req.URL.Query().Get("ts") == "10.1" {
						if req.URL.Query().Get("cursor") != "" {
							return response(`{"ok":false}`), nil
						}
						// A partial page also mentions the healthy PR. It must not be used.
						return response(`{"ok":true,"messages":[{"ts":"10.1","user":"U1","text":"<@U2> Please review #1"},{"ts":"10.2","thread_ts":"10.1","user":"U1","text":"<@U2> Please review #2"}],"response_metadata":{"next_cursor":"broken"}}`), nil
					}
					return response(`{"ok":true,"messages":[{"ts":"20.1","user":"U1","text":"<@U2> Please review #2"}]}`), nil
				case "/api/chat.postMessage":
					var body map[string]string
					if json.NewDecoder(req.Body).Decode(&body) != nil || body["thread_ts"] != "20.1" {
						t.Fatal("wrong acceptance", body)
					}
					return response(`{"ok":true,"channel":"C1","ts":"20.2"}`), nil
				case "/repos/sample/service/pulls/2/reviews":
					published++
					return response(`{"id":42}`), nil
				default:
					t.Fatal(req.URL)
					return nil, unavailable
				}
			})}}
			err := e.cycle(t.Context())
			if err == nil || !strings.Contains(err.Error(), "PR #1") || e.Runs != 1 || published != 1 || e.Jobs[2].Thread != "20.1" {
				t.Fatal(err, e.Runs, published, e.Jobs)
			}
			if j := e.Jobs[1]; source == "running" && (j == nil || j.Phase != "running") || source == "receipt" && j != nil {
				t.Fatal("failed PR advanced", j)
			}
			if source == "verdict" && e.Jobs[1].Phase != "publishing" {
				t.Fatal("lost publication fence")
			}
			if _, ok := e.Receipts["T1/C1/10.2"]; ok {
				t.Fatal("partial evidence persisted")
			}
		})
	}
}

func TestFirstDiscoveryIncludesExistingDiscussion(t *testing.T) {
	f := setup()
	e := f.restart()
	e.Policy.MaxRuns = 1
	e.Receipts = f.Requests
	e.feed = &subscription{}
	pr := fmt.Sprintf(`{"number":1,"changed_files":1,"state":"open","user":{"login":"writer"},"body":"Reviewers: @reader","head":{"sha":"%s"},"base":{"sha":"%s"}}`, head, base)
	discussion := "/olympus review " + head + "\nPlease reconsider"
	published := 0
	e.source = service{e.Policy, "github", "bot", "bot", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/graphql":
			return response(`{"data":{"viewer":{"login":"reader"}}}`), nil
		case "/api/auth.test":
			return response(`{"ok":true,"team_id":"T1","user_id":"U2"}`), nil
		case "/repos/sample/service/pulls":
			return response("[" + pr + "]"), nil
		case "/repos/sample/service/pulls/1":
			return response(pr), nil
		case "/repos/sample/service/issues/1/comments":
			return response(fmt.Sprintf(`[{"id":42,"user":{"login":"writer"},"body":%q,"html_url":"%s#issuecomment-42"}]`, discussion, e.Policy.url(1))), nil
		case "/api/conversations.replies":
			return response(`{"ok":true,"messages":[{"ts":"10.1","thread_ts":"9.1","user":"U1","text":"<@U2> Please review #1"}]}`), nil
		case "/api/chat.postMessage":
			return response(`{"ok":true,"channel":"C1","ts":"10.2"}`), nil
		case "/repos/sample/service/pulls/1/reviews":
			published++
			return response(`{"id":43}`), nil
		default:
			t.Fatal(req.URL)
			return nil, unavailable
		}
	})}}
	if err := e.cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if j := e.Jobs[1]; e.Runs != 1 || published != 1 || j == nil || j.ReplyID != 42 || j.ReplyKey != key(discussion) {
		t.Fatal(e.Runs, published, j)
	}
}

func TestBrokenBacklogParent(t *testing.T) {
	f := setup()
	s := f.Snapshot
	s.Requests = map[string]Receipt{}
	p := s.Pulls[1]
	p.Number = 2
	s.Pulls[2] = p
	j := Journal{Backlog: SlackBacklog{Threads: []string{"11.1", "12.1"}}}
	j.Receipts = map[string]Receipt{"old": {PR: 1, Thread: "11.1", Head: head}}
	svc := service{policy(), "gh", "bot", "bot", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Query().Get("ts") {
		case "":
			return response(`{"ok":true,"messages":[]}`), nil
		case "11.1":
			return response(`{"ok":false}`), nil
		}
		return response(`{"ok":true,"messages":[{"ts":"12.1","user":"U1","text":"<@U2> Please review #2"}]}`), nil
	})}}
	if err := svc.routeSlack(t.Context(), &j, s); err != nil || len(j.Backlog.Retry) != 1 || len(s.Requests) != 1 {
		t.Fatal(err, j.Backlog, s.Requests)
	}
}

func TestReplacementReceiptAfterUnreadableThread(t *testing.T) {
	for _, feed := range []bool{false, true} {
		f := setup()
		s := f.Snapshot
		s.Requests = map[string]Receipt{}
		j := Journal{Receipts: map[string]Receipt{"old": {PR: 1, Thread: "11.1", Head: head}}}
		if feed {
			j.feed = &subscription{}
			j.Receipts["new"] = Receipt{PR: 1, Thread: "12.1", Head: head, ID: "T1/C1/12.1"}
		}
		svc := service{policy(), "gh", "bot", "bot", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Query().Get("ts") == "11.1" {
				return nil, unavailable
			}
			return response(`{"ok":true,"messages":[{"ts":"12.1","user":"U1","text":"<@U2> Please review #1"}]}`), nil
		})}}
		if err := svc.routeSlack(t.Context(), &j, s); err != nil || s.blocked[1] != nil || len(s.Requests) != 1 {
			t.Fatal(err, s)
		}
	}
}
