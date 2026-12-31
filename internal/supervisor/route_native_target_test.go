package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func TestRouteNativeThreadTargetWake(t *testing.T) {
	for _, tc := range []struct {
		name, marker   string
		kind           assignment.SubjectKind
		allowed, stall bool
	}{
		{"own pull", "OLYMPUS WAITING #31", assignment.PR, true, false},
		{"assigned issue", "OLYMPUS WAITING issue #31", assignment.Issue, true, true},
		{"issue reviewer", "OLYMPUS WAITING issue #31", assignment.Issue, true, false},
		{"foreign pull", "OLYMPUS WAITING #31", assignment.PR, false, false},
		{"unassigned issue", "OLYMPUS WAITING issue #31", assignment.Issue, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rt, x, writer, reopen := followupFixture(t)
			routeRuntimeMarker(t, x, tc.marker)
			x.text = "<@U2> Please look at the Slack context."
			comments := []feedback{}
			outage, partial := tc.stall, false
			reads := 0
			authorized := tc.allowed
			x.rows[0].User.Login = x.Policy.Reviewer
			if !tc.allowed {
				x.rows[0].User.Login = x.Policy.Author
			}
			transport := x.svc.client.Transport
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/repos/sample/service/issues/31":
					body := map[string]any{"number": 31, "state": "open", "user": map[string]string{"login": x.Policy.Author}, "labels": []map[string]string{}}
					if authorized && tc.name == "issue reviewer" {
						body["body"] = "Reviewers: @reader"
					} else if authorized {
						body["labels"] = []map[string]string{{"name": "owner:" + x.Policy.Handle}}
					}
					raw, err := json.Marshal(body)
					return response(string(raw)), err
				case "/repos/sample/service/issues/31/comments":
					reads++
					if outage {
						return nil, unavailable
					}
					if partial {
						if req.URL.Query().Get("page") == "2" {
							return nil, unavailable
						}
						page := make([]feedback, 100)
						for i := range page {
							page[i].ID = int64(i + 1)
							page[i].User.Login = x.Policy.Author
						}
						raw, err := json.Marshal(page)
						return response(string(raw)), err
					}
					raw, err := json.Marshal(comments)
					return response(string(raw)), err
				default:
					return transport.RoundTrip(req)
				}
			})
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			if err := rt.executeMember(ctx, x.f); (err != nil) != tc.stall {
				t.Fatalf("initial typed marker returned %v", err)
			}
			followupStarts(t, x, 1)
			subject := assignment.Subject{Kind: tc.kind, Number: 31, Repo: rt.config.Repositories[x.Policy.Repo]}
			current := func() reconstore.ThreadEffect {
				t.Helper()
				latest := newestNativeThreads(writer.state, rt.owner.member(x.Policy.Handle))
				if len(latest) != 1 {
					t.Fatalf("expected one persisted thread, got %d", len(latest))
				}
				for _, effect := range latest {
					return effect
				}
				panic("unreachable")
			}
			first := current()
			if !tc.allowed {
				if first.Native.Interest != (assignment.Subject{}) || reads != 0 {
					t.Fatal("foreign target acquired a discussion subscription")
				}
				if err := rt.executeMember(ctx, x.f); err != nil {
					t.Fatal(err)
				}
				followupStarts(t, x, 1)
				return
			}
			if first.Native.Interest != subject || (first.Native.Coverage == (reconstore.NativeThreadTarget{})) != tc.stall {
				t.Fatalf("typed marker lacked its durable interest or complete empty baseline: %+v", first.Native)
			}
			rt = reopen()
			observe := func() error {
				return rt.owner.scanPulls(ctx, x.svc)
			}
			outage = false
			if err := observe(); err != nil || current().Native.Coverage.Discussion == (assignment.Digest{}) {
				t.Fatalf("initial complete empty baseline after restart: %v", err)
			}
			if err := rt.executeMember(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			followupStarts(t, x, 1)
			partial = true
			if err := observe(); !errors.Is(err, unavailable) {
				t.Fatalf("incomplete discussion was accepted: %v", err)
			}
			if err := rt.executeMember(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			followupStarts(t, x, 1)
			partial = false
			row := feedback{ID: 550, Body: "Please see the earlier discussion.", Created: time.Unix(400, 0).UTC()}
			row.User.Login = x.Policy.Author
			comments = append(comments, row)
			x.batch.Items[0].Kind = string(tc.kind)
			consume := func() error { return rt.slackEngine(x.f).consumeGithub(ctx, x.svc, x.f) }
			for n, change := range []func(){
				func() {},
				func() { comments[0].Body = "Edited explanation." },
				func() { comments = []feedback{} },
			} {
				change()
				x.batch.Items[0].Generation++
				for range 2 {
					if err := x.f.github.acceptContext(ctx, x.batch); err != nil {
						t.Fatal(err)
					}
					if err := consume(); err != nil {
						t.Fatal(err)
					}
					if err := observe(); err != nil {
						t.Fatal(err)
					}
				}
				if len(x.f.github.state.Pending) != 1 {
					t.Fatal("relay acknowledged an unstarted thread follow-up")
				}
				rt = reopen()
				for range 2 {
					if err := rt.executeMember(ctx, x.f); err != nil {
						t.Fatal(err)
					}
				}
				log := followupStarts(t, x, n+2)
				if strings.Count(log, "exec resume --json "+nativeID) != n+1 ||
					strings.Count(log, fmt.Sprintf("updated GitHub discussion for %s #31", tc.kind)) != n+1 {
					t.Fatalf("did not resume exactly once on changed discussion: %s", log)
				}
				if current().Native.Coverage.Discussion == (assignment.Digest{}) {
					t.Fatal("continuation lost its verified baseline")
				}
				if err := observe(); err != nil {
					t.Fatal(err)
				}
				if err := x.f.github.completeSelected(ctx, x.Policy.Handle, x.Policy.Repo); err != nil || len(x.f.github.state.Pending) != 0 {
					t.Fatalf("confirmed native continuation did not settle the relay hint: %v", err)
				}
			}
			comments = append(comments, row)
			if err := observe(); err != nil {
				t.Fatal(err)
			}
			authorized = false
			x.rows[0].User.Login = x.Policy.Author
			if err := rt.executeMember(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			if !current().Native.Withdrawn {
				t.Fatal("positive ownership loss did not fence the verified wait")
			}
			authorized = true
			x.rows[0].User.Login = x.Policy.Reviewer
			rt = reopen()
			if err := observe(); err != nil {
				t.Fatal(err)
			}
			_ = rt.executeMember(ctx, x.f)
			followupStarts(t, x, 4)
		})
	}
}
