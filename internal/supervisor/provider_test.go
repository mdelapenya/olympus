package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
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
			snap, err := svc.scan(context.Background(), nil)
			if fail != "" {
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
		return response(fmt.Sprintf(`[{"user":{"login":"reader"},"commit_id":"%s","state":"APPROVED","body":"ok [olympus:%s]","html_url":"%s#pullrequestreview-42"}]`, head, id, p.url(1))), nil
	})}}
	j := Job{Execution: id, Pull: Pull{Number: 1, Head: head}}
	if err := svc.publish(t.Context(), j, result{"APPROVE", "Verified"}); err != nil {
		t.Fatal(err)
	}
	snap := Snapshot{Reviews: map[string]Review{}}
	if err := svc.reviews(t.Context(), j.Pull, snap); err != nil || snap.Reviews[id].Head != head {
		t.Fatal(err, snap)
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
