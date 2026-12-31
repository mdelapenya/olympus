package supervisor

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestLegacyRemovalScheduledAdapter(t *testing.T) {
	const list = "/repos/sample/service/pulls"
	const assigned = "Reviewers: @reader"
	const reassigned = "Reviewers: @other"
	for _, tc := range []struct {
		name, inventory, detail   string
		partial, slackDown, fence bool
	}{
		{name: "negative before failed detail", inventory: reassigned, fence: true},
		{name: "negative before positive detail", inventory: reassigned, detail: assigned, fence: true},
		{name: "negative before failed page", inventory: reassigned, partial: true, fence: true},
		{name: "exact negative despite Slack failure", detail: reassigned, slackDown: true, fence: true},
		{name: "complete omission and failed detail"},
		{name: "reduced inventory and failed detail", inventory: "missing-body"},
		{name: "foreign inventory and failed detail", inventory: "wrong-repo"},
		{name: "omission and reduced detail", detail: "missing-body"},
		{name: "omission and foreign detail", detail: "wrong-repo"},
		{name: "omission and wrong pull detail", detail: "wrong-number"},
		{name: "positive current detail", detail: assigned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup()
			f.tick(t)
			original := *f.tick(t).Jobs[1]
			pr := func(n int, body string) map[string]any {
				row := map[string]any{
					"number": n, "state": "open", "changed_files": 1,
					"user": map[string]string{"login": "writer"},
					"head": map[string]string{"sha": head},
					"base": map[string]any{"sha": base, "repo": map[string]string{"full_name": "sample/service"}},
				}
				switch body {
				case "wrong-repo":
					row["base"] = map[string]any{"sha": base, "repo": map[string]string{"full_name": "elsewhere/service"}}
					row["body"] = reassigned
				case "wrong-number":
					row["number"] = 89
					row["body"] = reassigned
				case "missing-body":
				default:
					row["body"] = body
				}
				return row
			}
			page2, detailReads := 0, 0
			posts := 0
			svc := service{policy(), "github", "bot", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				var value any
				switch req.URL.Path {
				case "/graphql":
					return response(`{"data":{"viewer":{"login":"reader"}}}`), nil
				case "/api/auth.test":
					if tc.slackDown {
						return response(`{"ok":false}`), nil
					}
					return response(`{"ok":true,"team_id":"T1","user_id":"U2"}`), nil
				case "/api/chat.postMessage":
					posts++
					return response(`{"ok":true,"channel":"C1","ts":"104.1"}`), nil
				case list:
					if req.URL.Query().Get("page") == "2" {
						page2++
						r := response("")
						r.StatusCode = http.StatusNotFound
						return r, nil
					}
					rows := []map[string]any{pr(2, assigned)}
					if tc.inventory != "" {
						rows = append(rows, pr(1, tc.inventory))
					}
					if tc.partial {
						for n := 3; n <= 100; n++ {
							row := pr(n, reassigned)
							rows = append(rows, row)
						}
					}
					value = rows
				case list + "/1":
					detailReads++
					if tc.detail == "" {
						r := response("")
						r.StatusCode = http.StatusNotFound
						return r, nil
					}
					value = pr(1, tc.detail)
				case list + "/2":
					value = pr(2, assigned)
				case "/repos/sample/service/issues/1/comments", "/repos/sample/service/issues/2/comments":
					return response("[]"), nil
				case "/api/conversations.history", "/api/conversations.replies":
					return response(`{"ok":true,"messages":[]}`), nil
				default:
					t.Fatalf("unexpected request %s", req.URL)
				}
				payload, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				return response(string(payload)), nil
			})}}
			e := f.restart()
			e.source = svc
			err := e.cycle(t.Context())
			persisted := f.restart()
			j := persisted.Jobs[1]
			if j.Revoked != tc.fence || j.RetiredAt.IsZero() == tc.fence || persisted.Runs != 1 || j.Execution != original.Execution {
				t.Fatalf("removal fence = %v at %v, phase %s, runs %d, scan error %v", j.Revoked, j.RetiredAt, j.Phase, persisted.Runs, err)
			}
			switch {
			case tc.partial:
				if err == nil || page2 != 1 {
					t.Fatalf("page 2 failures = %d, scan error %v", page2, err)
				}
			case tc.slackDown:
				if err == nil || detailReads != 1 || posts != 0 {
					t.Fatalf("exact reads %d, notices %d, scan error %v", detailReads, posts, err)
				}
			default:
				sibling := persisted.Jobs[2]
				if detailReads != 1 || sibling == nil || sibling.Phase != "waiting" {
					t.Fatalf("independent pull did not progress, exact reads %d, sibling %+v, scan error %v", detailReads, sibling, err)
				}
				if tc.detail == assigned {
					if err != nil || tc.fence && posts != 1 || !tc.fence && posts != 0 {
						t.Fatalf("scan error %v, unexpected notices %d", err, posts)
					}
				} else if err == nil {
					t.Fatalf("incomplete detail read for %s", tc.name)
				}
			}
			// A later successful observation remains necessary for progress.
			f.Pulls[1] = original.Pull
			p := f.Pulls[1]
			p.Head = base
			f.Pulls[1] = p
			f.tick(t)
			recovered := f.tick(t)
			if tc.fence && (recovered.Runs != 1 || recovered.Jobs[1].Execution != original.Execution || recovered.Jobs[1].Phase != "retired") ||
				!tc.fence && (recovered.Runs != 2 || recovered.Jobs[1].Generation != 2 || !recovered.Jobs[1].Inherited) {
				t.Fatalf("post-recovery runs = %d, job = %+v", recovered.Runs, recovered.Jobs[1])
			}
		})
	}
}

func TestLegacyRemovalUnverifiedFallback(t *testing.T) {
	f := setup()
	f.tick(t)
	original := *f.tick(t).Jobs[1]
	cached := original.Pull
	cached.Assigned = false
	f.Pulls[1] = cached
	f.blocked[1] = unavailable
	if err := f.restart().cycle(t.Context()); err == nil {
		t.Fatal("expected blocked detail")
	}
	e := f.restart()
	if j := e.Jobs[1]; j.Revoked || !j.RetiredAt.IsZero() || j.Execution != original.Execution || e.Runs != 1 {
		t.Fatalf("cached row was treated as fresh authority: %+v", j)
	}
	delete(f.blocked, 1)
	f.Pulls[1] = original.Pull
	f.tick(t)
	if e := f.restart(); e.Runs != 1 || e.Jobs[1].Phase != "complete" {
		t.Fatal(e.Runs, e.Jobs[1])
	}
}
