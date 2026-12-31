package supervisor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

type teamReleaseWriter struct {
	reconstore.Writer
	onReserved func()
}

func (w *teamReleaseWriter) Apply(ctx context.Context, id reconstore.ChangeID, expect reconstore.Expect, delta reconstore.Delta) (reconstore.CommitReceipt, error) {
	receipt, err := w.Writer.Apply(ctx, id, expect, delta)
	if err != nil || w.onReserved == nil {
		return receipt, err
	}
	for _, row := range delta.Assignments {
		for _, attempt := range row.Attempts {
			if attempt.State == assignment.AttemptReserved {
				w.onReserved()
				w.onReserved = nil
				return receipt, nil
			}
		}
	}
	return receipt, nil
}

func TestTeamSecondaryLaunchContract(t *testing.T) {
	tests := []struct {
		name   string
		revoke func(*reconcileE2E)
		want   error
	}{
		{"independent grant and primary roster", nil, nil},
		{"primary sender removed after reservation", func(x *reconcileE2E) {
			p := x.policy
			p.Sender = "U3"
			x.write(p.Handle+"/policy.json", p)
		}, changed},
		{"secondary author mapping removed after reservation", func(x *reconcileE2E) {
			x.write(x.policy.Handle+"/review-repositories.json", map[string][]Candidate{
				e2eSecondary: {{Login: x.policy.Author, Bot: "U3"}},
			})
		}, changed},
		{"secondary native enrollment removed after reservation", func(x *reconcileE2E) {
			path := filepath.Join(x.policy.Handle, "review-sessions.json")
			var enrollment reviewEnrollment
			if err := readPrivate(filepath.Join(x.root, path), &enrollment); err != nil {
				x.t.Fatal(err)
			}
			enrollment.Repositories = nil
			x.write(path, enrollment)
		}, changed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newE2EForge()
			for ts := range f.text {
				if ts != "103.1" {
					delete(f.text, ts)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(f.serve))
			t.Cleanup(server.Close)
			x := newReconcileE2E(t, "active", server.URL)
			t.Setenv("HOME", x.root)
			t.Setenv("PATH", x.root)
			groups, err := loadGroups(x.root)
			if err != nil {
				t.Fatal(err)
			}
			writer := &teamReleaseWriter{Writer: x.store}
			if test.revoke != nil {
				writer.onReserved = func() { test.revoke(x) }
			}
			rt, err := newSelectedRuntime(x.root, x.selector, x.config, groups, writer)
			if err != nil {
				t.Fatal(err)
			}
			member := rt.members[x.policy.Handle]
			if err := rt.slackPass(t.Context(), member); err != nil {
				t.Fatal(err)
			}
			before := x.row(x.state(), e2eSecondary, 31)
			if before.Generation != 1 || !before.Subscription || before.Authority.Recipient.Source.Slack.MessageTS != "103.1" {
				t.Fatal("secondary admission control failed")
			}
			if err := rt.executeMember(t.Context(), member); !errors.Is(err, test.want) {
				t.Fatalf("release returned %v, want %v", err, test.want)
			}
			state := x.state()
			after := x.row(state, e2eSecondary, 31)
			if len(state.Assignments) != 1 || len(after.Attempts) != 1 || after.Authority != before.Authority {
				t.Fatal("release lost or widened the exact secondary assignment")
			}
			if test.revoke == nil {
				if got := f.launchLog(); len(got) != 1 || got[0] != e2eSecondary+"@"+head || after.Turn != assignment.TurnFinished {
					t.Fatal("stock secondary review did not finish", got, after.Turn)
				}
				return
			}
			for _, attempt := range after.Attempts {
				if attempt.State != assignment.AttemptRejected || len(f.launchLog()) != 0 {
					t.Fatal("revoked secondary launch crossed Start", attempt.State)
				}
			}
		})
	}
}

func TestRuntimeReconcileReviewReadBackNeedsOneNewVerdict(t *testing.T) {
	rt, x := runtimeFixture(t, newReconciliationFixtureWriter(), "active")
	if err := rt.slackPass(t.Context(), x.f); err != nil {
		t.Fatal(err)
	}
	state, _, err := rt.owner.writer.Snapshot(t.Context(), reconstore.Scope{All: true})
	if err != nil || len(state.Assignments) != 1 {
		t.Fatal("expected one assignment", err)
	}
	var a assignment.Reservation
	for _, row := range state.Assignments {
		a = assignment.Reservation{Assignment: row.Key, Revision: row.Revision, Source: row.Authority, Grant: row.Grant}
	}
	now := time.Now().UTC().Truncate(time.Second)
	x.recordProviderReview(now)
	baseline := reviewIDs(t.Context(), x.svc, int(a.Assignment.Target.Number))
	assert := func(want bool) {
		t.Helper()
		got, err := rt.verifyReviewTurn(t.Context(), a, nativeID, assignment.TurnFinished, now, baseline)
		if err != nil || (got != (assignment.Digest{})) != want {
			t.Fatalf("review attribution got %x, %v, want proof %t", got, err, want)
		}
	}
	assert(false)
	x.recordProviderReview(now)
	x.posts[1].State = "DISMISSED"
	assert(false)
	x.posts[1].State = "CHANGES_REQUESTED"
	assert(true)
	x.recordProviderReview(now)
	assert(false)
	x.posts = x.posts[:2]
	x.rows[0].Head.SHA = strings.Repeat("e", 40)
	assert(false)
	x.rows[0].Head.SHA = head
	baseline = nil
	assert(false)
}
