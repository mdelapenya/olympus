package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func TestSlackReconcileRetiredReference(t *testing.T) {
	for _, test := range []struct {
		name, text, reason string
		extra, launch      bool
	}{
		{name: "late history follow-up", text: "<@U2> follow up on #31", reason: "review-retired"},
		{name: "mixed references stay held", text: "<@U2> follow up on #31 and #32", reason: "review-association-ambiguous"},
		{name: "ordinary handoff", text: "<@U2> Could you check the notes in this thread?", launch: true},
		{name: "same number in another repository", text: "<@U2> Could you review https://github.com/sample/tools/pull/31 when you can?", extra: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			x := newSlackReviewFixture(t, test.text)
			x.feed = nil
			x.ReviewSessions = map[int]ReviewSession{31: {RetiredAt: time.Unix(104, 0).UTC()}}
			p := x.Policy
			p.Repo, p.secondary = "sample/tools", true
			x.routes = map[string]Policy{p.Repo: p}
			x.native.Repositories = map[string]string{p.Repo: "9.0"}
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/api/conversations.history" {
					return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":%q,"user":"U1","text":%q}]}`, slackReviewTS, x.text)), nil
				}
				return x.request(req)
			})
			if err := x.receive(t.Context(), x.svc, x.f.config, inbox{}); err != nil {
				t.Fatal(err)
			}
			if err := x.dispatchEvents(t.Context(), x.svc, x.f.dir); err != nil {
				t.Fatal(err)
			}
			m := x.Mentions[slackReviewTS]
			if m == nil || m.Routing != test.reason || (len(x.executions) == 1) != test.launch {
				t.Fatalf("unexpected intake disposition: %+v, starts=%d", m, len(x.executions))
			}
			if test.extra {
				state := x.Repositories[p.Repo]
				if state == nil || len(state.Receipts) != 1 || m.SubjectRepo != p.Repo || len(x.Receipts) != 0 {
					t.Fatalf("qualified review did not use independent repository: %+v", m)
				}
			}
		})
	}
}

func TestSlackReconcileDeletedLatest(t *testing.T) {
	x := newWakeFixture(t, "review")
	x.f.config.Since = "9.0"
	group := channelGroup{path: x.f.path, since: "9.0", members: []*subscription{x.f}}
	phase, reads, newReads := 0, 0, 0
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/conversations.history":
			switch phase {
			case 0:
				return response(`{"ok":true,"messages":[{"ts":"100.1","reply_count":1,"latest_reply":"110.1"}]}`), nil
			case 1:
				// Omitted reply metadata is not authoritative zero.
				return response(`{"ok":true,"messages":[{"ts":"100.1"}]}`), nil
			case 2:
				return response(`{"ok":true,"messages":[{"ts":"100.1","reply_count":0}]}`), nil
			default:
				return response(`{"ok":true,"messages":[{"ts":"100.1","reply_count":1,"latest_reply":"111.1"}]}`), nil
			}
		case "/api/conversations.replies":
			reads++
			if phase == 3 {
				newReads++
				return response(`{"ok":true,"messages":[{"ts":"100.1","reply_count":1,"latest_reply":"111.1"},{"ts":"111.1","thread_ts":"100.1","user":"U1","text":"<@U2> question"}]}`), nil
			}
			return response(`{"ok":true,"messages":[{"ts":"100.1"}]}`), nil
		default:
			t.Fatal(req.URL)
			return nil, unavailable
		}
	})
	var state channelState
	scan := func() ReplyCursor {
		t.Helper()
		if err := group.scan(t.Context(), x.svc); err != nil {
			t.Fatal(err)
		}
		if err := readPrivate(group.path, &state); err != nil {
			t.Fatal(err)
		}
		return state.Replies["100.1"]
	}
	if c := scan(); c.Count != 1 || c.Seen != 0 || !x.f.discoveryPending(nil) {
		t.Fatalf("empty result hid advertised reply: %+v", c)
	}
	phase = 1
	if c := scan(); c.Count != 1 || c.Seen != 0 || c.Latest != "110.1" {
		t.Fatalf("missing metadata treated as zero: %+v", c)
	}
	if x.f.discoveryPending(nil) {
		t.Fatal("an unresolved thread still gates unrelated discovery")
	}
	phase = 2
	if c := scan(); c.Count != 0 || c.Seen != 0 || c.Latest != "" {
		t.Fatalf("verified zero did not settle: %+v", c)
	}
	before := reads
	for range 3 {
		scan()
	}
	if reads != before || x.f.discoveryPending(nil) {
		t.Fatalf("settled empty thread still read: before=%d after=%d", before, reads)
	}
	phase = 3
	for range 3 {
		scan()
	}
	if newReads != 1 || len(state.Pending[x.Policy.Bot]) != 1 || state.Replies["100.1"].Through != "111.1" {
		t.Fatalf("a new reply did not settle exactly once: reads=%d state=%+v", newReads, state)
	}
}

func TestSlackReconcileEnrollmentCutoff(t *testing.T) {
	x := newWakeFixture(t, "review")
	for _, tc := range []struct {
		name, cutoff string
		reason       reconpolicy.Reason
	}{
		{"missing cutoff", "", reconpolicy.MentionSinceMissing},
		{"malformed", "2.bad", reconpolicy.MentionSinceInvalid},
		{"zero", "0.0", reconpolicy.MentionSinceInvalid},
		{"before enrollment", "0.9", reconpolicy.MentionSinceBeforeEnrollment},
		{"overflow", "253402300800.0", reconpolicy.MentionSinceInvalid},
		{"too precise", "100.0102030405", reconpolicy.MentionSinceInvalid},
		{"valid old shape", "2.0", ""},
		{"valid nine digits", "100.010203040", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x.write("mentions.json", mentionConfig{Since: tc.cutoff})
			_, err := readMentionConfig(x.f.dir, x.Policy)
			if tc.reason == "" && err != nil || tc.reason != "" && (!errors.Is(err, badHandoff) || !strings.Contains(err.Error(), string(tc.reason))) {
				t.Fatalf("cutoff %q returned %v", tc.cutoff, err)
			}
		})
	}
}

func TestSlackReconcileTypedSharedIngress(t *testing.T) {
	for _, via := range []string{"history", "socket"} {
		t.Run(via, func(t *testing.T) {
			x := newSlackReviewFixture(t, "<@U2> <@U4> Could you review the changes in https://github.com/sample/service/pull/31 when you can?")
			writer := newReconciliationFixtureWriter()
			pin := reconciliationRepo{key: assignment.RepoKey{Host: "github.com", ID: 10}, reader: "fixture-reader"}
			owner := &reconciliationOwner{writer: writer, installation: "fixture", epoch: 1,
				repositories: map[string]reconciliationRepo{x.Policy.Repo: pin}}
			x.reconciliation = owner
			sibling := x.Policy
			sibling.Handle, sibling.Bot = "sibling", "U4"
			x.f.audience = []Policy{x.Policy, sibling}
			member := owner.member(x.Policy.Handle)
			subject := assignment.Subject{Repo: pin.key, Kind: assignment.PR, Number: 31}
			k := assignment.AssignmentKey{Member: member, Role: assignment.Reviewer, Phase: assignment.Implementation, Target: subject}
			source := message{User: x.Policy.Sender, Text: x.text, Ts: slackReviewTS}
			original := slackReviewEvent(member, slackSource(x.Policy, source))
			p, err := x.svc.convert(x.rows[0])
			if err != nil {
				t.Fatal(err)
			}
			proof := typedFixtureReview(t, k, x.Policy, p)
			owner.reviewProof = func(ctx context.Context, s service, got assignment.EventRef, p Pull) (reviewProof, error) {
				if got != original {
					t.Fatal("wrong Slack source revision")
				}
				read, err := s.reviewSlackRead(ctx, got)
				proof.request.Source, proof.facts.Slack = slackSource(s.Policy, source), read
				proof.request.Head, proof.request.Base, proof.facts.Pull.Head = p.Head, p.Base, p.Head
				return proof, err
			}
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/api/conversations.info":
					return response(`{"ok":true,"channel":{"id":"C1","is_member":true}}`), nil
				case "/api/conversations.history", "/api/conversations.replies":
					raw, _ := json.Marshal(map[string]any{"ok": true, "messages": []message{source}})
					return response(string(raw)), nil
				}
				return x.request(req)
			})
			var box inbox
			if via == "socket" {
				raw := fmt.Sprintf(`{"Refs":[{"Channel":"C1","Ts":%q,"Thread":%q,"User":"U1"}]}`, slackReviewTS, slackReviewTS)
				if err := json.Unmarshal([]byte(raw), &box); err != nil {
					t.Fatal(err)
				}
			} else {
				group := channelGroup{members: []*subscription{x.f}, since: x.f.config.Since, path: x.f.path}
				if err := group.scan(t.Context(), x.svc); err != nil {
					t.Fatal(err)
				}
			}
			writer.fault = func(delta reconstore.Delta) error {
				for _, item := range delta.Records {
					if v, ok := item.Value.(reconstore.Recipient); ok && v.State == assignment.EventQueued {
						return reconstore.ErrUnavailable
					}
				}
				return nil
			}
			if err := x.receive(t.Context(), x.svc, x.f.config, box); !errors.Is(err, reconstore.ErrUnavailable) {
				t.Fatal("expected failure before disposition commit", err)
			}
			if row := writer.state.Assignments[k]; row.Generation != 1 || !row.Subscription || row.Authority != original || writer.fanouts != 1 {
				t.Fatalf("assignment and fanout did not precede the disposition: %+v", row)
			}
			writer.fault = nil
			x.restart()
			x.reconciliation = owner
			x.now = func() time.Time { return time.Unix(200, 0).UTC() }
			if err := x.receive(t.Context(), x.svc, x.f.config, box); err != nil {
				t.Fatal(err)
			}
			delivery := reconstore.DeliveryKey{Source: original.Recipient.Source, Revision: original.Revision}
			for handle, want := range map[string]assignment.EventState{x.Policy.Handle: assignment.EventQueued, sibling.Handle: assignment.EventPending} {
				key := (reconstore.Recipient{Delivery: delivery, Member: owner.member(handle)}).Key()
				v, ok := writer.state.Records[key].Value.(reconstore.Recipient)
				if !ok || v.State != want {
					t.Fatalf("recipient %s state=%q want %q", handle, v.State, want)
				}
			}
			if row := writer.state.Assignments[k]; len(row.Events) != 1 || len(x.executions) != 0 || writer.fanouts != 1 {
				t.Fatalf("duplicate source queued additional work: events=%d launches=%d fanouts=%d", len(row.Events), len(x.executions), writer.fanouts)
			}
			x.rows[0].Head.SHA = base
			for range 2 {
				if err := owner.reconcileExact(t.Context(), x.svc, pin, subject, nil); err != nil {
					t.Fatal(err)
				}
			}
			if row := writer.state.Assignments[k]; len(row.Events) != 2 || row.Authority != original || row.Revision.Head != base || writer.fanouts != 2 {
				t.Fatal("GitHub-only wake lost the source or duplicated the head")
			}
		})
	}
}

func TestSlackReconcileExactSourceProof(t *testing.T) {
	x := newWakeFixture(t, "review")
	k := assignment.MemberKey{Installation: "fixture", Member: x.Policy.Handle}
	m := message{User: x.Policy.Sender, Ts: "102.1", Text: "<@U2> Could you review PR #31 when you can?"}
	event := slackReviewEvent(k, slackSource(x.Policy, m))
	for _, test := range []struct {
		name, membership, edit      string
		wantMembership, wantMessage reconpolicy.FactState
		wantErr                     bool
	}{
		{name: "verified", membership: `{"ok":true,"channel":{"id":"C1","is_member":true}}`, wantMembership: reconpolicy.Verified, wantMessage: reconpolicy.Verified},
		{name: "removed", membership: `{"ok":true,"channel":{"id":"C1","is_member":false}}`, wantMembership: reconpolicy.Rejected, wantMessage: reconpolicy.Verified},
		{name: "unknown", membership: `{"ok":true,"channel":{"id":"C1"}}`, wantErr: true},
		{name: "wrong channel", membership: `{"ok":true,"channel":{"id":"C2","is_member":true}}`, wantErr: true},
		{name: "edited same text", membership: `{"ok":true,"channel":{"id":"C1","is_member":true}}`, edit: `,"edited":{"ts":"103.1"}`, wantMembership: reconpolicy.Verified, wantMessage: reconpolicy.Rejected},
	} {
		t.Run(test.name, func(t *testing.T) {
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/api/conversations.info":
					return response(test.membership), nil
				case "/api/conversations.replies":
					return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"102.1","user":"U1","text":%q%s}]}`, m.Text, test.edit)), nil
				}
				return x.request(req)
			})
			read, err := x.svc.reviewSlackRead(t.Context(), event)
			if (err != nil) != test.wantErr || read.Membership != test.wantMembership || read.Message != test.wantMessage {
				t.Fatalf("read states membership=%v message=%v error=%v", read.Membership, read.Message, err)
			}
		})
	}
	for raw, allow := range map[string]bool{
		slack + "conversations.info?channel=C1":                          true,
		slack + "conversations.info?channel=C2":                          false,
		slack + "conversations.info?channel=C1&channel=C1":               false,
		slack + "conversations.info?channel=C1&include_num_members=true": false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		req := providerRequest{Method: "GET", URL: raw}
		if req.allowed(u, x.Policy.Repo, "C1") != allow {
			t.Errorf("bridge allowed=%t for %s", !allow, raw)
		}
		if allow {
			got, err := req.authorizedRequest(t.Context(), x.Policy.Repo, "C1", "forge-fixture", "slack-fixture")
			if err != nil || got.Header.Get("Authorization") != "Bearer slack-fixture" {
				t.Fatal("membership check did not use Slack identity", err)
			}
		}
	}
}

func TestSlackReconcileRotatingReplyRevision(t *testing.T) {
	x := newWakeFixture(t, "review")
	now := time.Unix(200, 0).UTC()
	x.now = func() time.Time { return now }
	edited, reads := false, 0
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		const root = `{"ts":"100.1","reply_count":1,"latest_reply":"101.1"}`
		switch req.URL.Path {
		case "/api/conversations.history":
			return response(`{"ok":true,"messages":[` + root + `]}`), nil
		case "/api/conversations.replies":
			reads++
			edit := ""
			if edited {
				edit = `,"edited":{"ts":"102.1"}`
			}
			return response(`{"ok":true,"messages":[` + root + `,{"ts":"101.1","thread_ts":"100.1","user":"U1","text":"<@U2> question"` + edit + `}]}`), nil
		default:
			t.Fatal(req.URL)
			return nil, unavailable
		}
	})
	scan := func() ReplyCursor {
		t.Helper()
		if err := x.scanMentions(t.Context(), x.svc, "9.0", func(message, string) {}); err != nil {
			t.Fatal(err)
		}
		return x.ReplyCursors["100.1"]
	}
	before := scan()
	edited = true
	now = now.Add(time.Minute)
	scan()
	now = now.Add(15 * time.Minute)
	after := scan()
	previous, found := before.Evidence.Replies["101.1"]
	next, current := after.Evidence.Replies["101.1"]
	if !found || !current || next.Revision == previous.Revision || after.Through != before.Through || reads != 2 {
		t.Fatalf("edit with unchanged reply count was not reconciled: reads=%d current=%t prior=%t", reads, current, found)
	}
}
