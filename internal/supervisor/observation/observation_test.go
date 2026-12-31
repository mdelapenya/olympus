package observation

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

var (
	member = assignment.MemberKey{Installation: "fixture-site", Member: "reviewer"}
	repo   = assignment.RepoKey{Host: "github.com", ID: 123}
	pr     = assignment.Subject{Repo: repo, Kind: assignment.PR, Number: 27}
)

func evidence(s string) assignment.Digest { return sha256.Sum256([]byte(s)) }

func verified[T any](value T) Field[T] {
	return Field[T]{Status: Known, Value: value, Proof: evidence(fmt.Sprint(value))}
}

type forgeFixture struct {
	Number     uint64
	State      ObjectState
	Assigned   *bool
	Head       string
	Discussion string
	Order      uint64
}

func detailRead(subject assignment.Subject, seq uint64) ReadToken {
	return ReadToken{Scope: ScanScope{Provider: GitHub, Member: member, Reader: "verified-viewer",
		Repo: subject.Repo, Subject: subject, Endpoint: "pull-detail"}, Epoch: 1, Seq: seq}
}

func readDetail(t *testing.T, server *httptest.Server, token ReadToken) Observation {
	t.Helper()
	ctx := t.Context()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		server.URL+"/pulls/"+strconv.FormatUint(token.Scope.Subject.Number, 10), nil)
	if err != nil {
		t.Fatal(err)
	}
	out := Observation{Read: token, Object: token.Scope.Subject, Origin: Detail}
	response, err := server.Client().Do(req)
	if err != nil {
		out.Fields.State.Status = Failed
		return out
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusNotFound:
		out.Fields.State = Field[ObjectState]{Status: Missing, Reason: "object inaccessible"}
	case http.StatusOK:
		var row forgeFixture
		if err := json.NewDecoder(response.Body).Decode(&row); err != nil || row.Number != out.Object.Number {
			out.Fields.State = Field[ObjectState]{Status: Partial, Reason: "object identity unverified"}
			return out
		}
		if row.State != "" {
			out.Fields.State = verified(row.State)
		}
		out.Fields.Role = assignment.Reviewer
		if row.Assigned != nil {
			out.Fields.Member = verified(*row.Assigned)
		}
		if row.Head != "" {
			out.Fields.Revision = verified(assignment.Revision{Head: row.Head})
		}
		out.Fields.Discussion = Field[assignment.Digest]{Status: Failed, Reason: "discussion unavailable"}
		if row.Discussion != "" {
			out.Fields.Discussion = verified(evidence(row.Discussion))
		}
		out.Provenance = Provenance{OrderDomain: "verified-provider-revision", Order: row.Order}
	default:
		out.Fields.State = Field[ObjectState]{Status: Failed, Reason: "detail read failed"}
	}
	return out
}

func serveForge(t *testing.T, response func(string) (int, forgeFixture)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, row := response(r.URL.Path)
		w.WriteHeader(status)
		if status == http.StatusOK {
			if err := json.NewEncoder(w).Encode(row); err != nil {
				t.Error(err)
			}
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestMissingDetailAndIndependentCoverage(t *testing.T) {
	second := pr
	second.Number++
	open := true
	for _, code := range []int{http.StatusNotFound, http.StatusBadGateway, http.StatusOK} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			server := serveForge(t, func(path string) (int, forgeFixture) {
				switch path {
				case "/pulls/27":
					// The successful control for this status is structurally reduced.
					return code, forgeFixture{Number: 902, State: Closed}
				case "/pulls/28":
					return http.StatusOK, forgeFixture{Number: 28, State: Open, Assigned: &open, Head: "head", Order: 2}
				default:
					return http.StatusNotFound, forgeFixture{}
				}
			})
			firstRead, secondRead := detailRead(pr, 1), detailRead(second, 1)
			first := readDetail(t, server, firstRead)
			expectedStatus := map[int]Status{404: Missing, 502: Failed, 200: Partial}[code]
			if first.Fields.State.Status != expectedStatus {
				t.Fatalf("read classification = %v, want %v", first.Fields.State.Status, expectedStatus)
			}
			firstWake := Wake{Epoch: "relay-epoch", Observer: "fixture", Installation: 9, Member: member, Subject: pr, Generation: 7}
			secondWake := firstWake
			secondWake.Subject = second
			firstTargets := ReadTargets{Read: firstRead, Wakes: []Wake{firstWake}}
			secondTargets := ReadTargets{Read: secondRead, Wakes: []Wake{secondWake}}
			if _, ok := first.ForFence(assignment.Reviewer, 1); ok ||
				first.Completes(firstTargets, firstWake, Requirements{}, 1) {
				t.Fatal("omitted object without verified detail retired or completed a wake")
			}
			other := readDetail(t, server, secondRead)
			need := Requirements{Membership: assignment.Reviewer, Revision: true}
			if !other.Completes(secondTargets, secondWake, need, 1) {
				t.Fatal("verified sibling detail was blocked")
			}
			changed := secondWake
			changed.Generation++
			changedRecipient := secondWake
			changedRecipient.Member.Member = "different-reviewer"
			discussion := need
			discussion.Discussion = true
			baseOnly := other
			baseOnly.Fields.Revision = verified(assignment.Revision{Base: "base-only"})
			if baseOnly.Completes(secondTargets, secondWake, need, 1) ||
				other.Completes(secondTargets, changed, need, 1) ||
				other.Completes(secondTargets, changedRecipient, need, 1) ||
				other.Completes(secondTargets, firstWake, need, 1) ||
				other.Completes(secondTargets, secondWake, discussion, 1) ||
				other.Completes(secondTargets, secondWake, need, 2) {
				t.Fatal("detail covered a different generation, recipient, object or stream")
			}
		})
	}
}

func TestExplicitClosureFromDetailOnly(t *testing.T) {
	server := serveForge(t, func(string) (int, forgeFixture) {
		return http.StatusOK, forgeFixture{Number: pr.Number, State: Closed, Order: 3}
	})
	token := detailRead(pr, 2)
	closed := readDetail(t, server, token)
	inventory := closed
	inventory.Origin = Inventory
	inventory.Read.Scope.Subject = assignment.Subject{}
	inventory.Read.Scope.Endpoint = "open-pulls"
	if _, ok := inventory.ForFence(assignment.Reviewer, 2); ok {
		t.Fatal("inventory produced a retirement fact")
	}
	fact, ok := closed.ForFence(assignment.Reviewer, 2)
	if !ok || fact.Status != assignment.Closed || fact.Scope.Target != pr {
		t.Fatalf("explicit closure = %v, %v", fact, ok)
	}
	wake := Wake{Epoch: "epoch", Observer: "fixture", Installation: 1, Member: member, Subject: pr, Generation: 4}
	if !closed.Completes(ReadTargets{token, []Wake{wake}}, wake, Requirements{}, 2) {
		t.Fatal("explicit closure did not complete the exact detail obligation")
	}
}

func TestLateRemovalFencesDelayedRequest(t *testing.T) {
	read := func(seq uint64, present bool) Observation {
		server := serveForge(t, func(string) (int, forgeFixture) {
			return http.StatusOK, forgeFixture{Number: pr.Number, State: Open, Assigned: &present, Head: "same-head", Order: seq}
		})
		return readDetail(t, server, detailRead(pr, seq))
	}
	newer, late, older := read(3, true), read(2, false), read(1, true)
	if _, ok := older.ForFence(assignment.Reviewer, 3); ok {
		t.Fatal("superseded positive could release work")
	}
	current, ok := newer.ForFence(assignment.Reviewer, 3)
	if !ok || current.Status != assignment.Present {
		t.Fatal("current positive was rejected")
	}
	removal, ok := late.ForFence(assignment.Reviewer, 3)
	if !ok || removal.Status != assignment.Removed {
		t.Fatal("late verified removal was dropped")
	}
	state := assignment.State{
		Assignments: map[assignment.AssignmentKey]assignment.Assignment{},
		Fences:      map[assignment.FenceKey]assignment.Fence{},
	}
	apply := func(input assignment.Input) {
		t.Helper()
		delta, err := assignment.Reduce(state, input)
		if err != nil {
			t.Fatal(err)
		}
		maps.Copy(state.Fences, delta.Fences)
		maps.Copy(state.Assignments, delta.Assignments)
	}
	apply(current)
	apply(removal)
	apply(removal)
	if fence := state.Fences[removal.Scope]; fence.Epoch != 1 || len(fence.Barriers) != 1 || len(state.Assignments) != 0 {
		t.Fatalf("late removal before receipt did not create exactly one barrier: %+v", fence)
	}
	key := assignment.AssignmentKey{Member: member, Role: assignment.Reviewer, Phase: assignment.Implementation, Target: pr}
	old := assignment.SlackKey{Workspace: "workspace", Channel: "channel", RootTS: "1.1", MessageTS: "2.1"}
	ref := assignment.EventRef{Recipient: assignment.RecipientKey{Member: member, Source: assignment.SourceKey{Slack: old}}, Revision: evidence("old")}
	apply(assignment.Request{Sequence: 1, RevisionOrder: 1, Authority: assignment.Authority{
		State: assignment.Allow, Assignment: key, Proof: evidence("authority"), Grant: assignment.GrantRevision(evidence("grant")),
		Revision: assignment.Revision{Head: "same-head"}, Freshness: old, Event: ref,
	}})
	if got := state.Assignments[key].Events[ref]; got.State != assignment.EventPending || got.Reason != "retirement-cutoff-unverified" {
		t.Fatalf("delayed receipt crossed the barrier: %+v", got)
	}
	upper, err := assignment.ParseSlackStamp("2.10")
	if err != nil {
		t.Fatal(err)
	}
	apply(assignment.Cutoff{Scope: removal.Scope, Barrier: removal.Key, Epoch: 1, Workspace: old.Workspace,
		Upper: upper, Issuer: "fixture-clock", Proof: evidence("cutoff")})
	request := assignment.Request{Sequence: 1, RevisionOrder: 1, Authority: assignment.Authority{
		State: assignment.Allow, Assignment: key, Proof: evidence("authority"), Grant: assignment.GrantRevision(evidence("grant")),
		Revision: assignment.Revision{Head: "same-head"}, Freshness: old, Event: ref,
	}}
	apply(request)
	if event := state.Assignments[key].Events[ref]; event.State != assignment.EventRejected {
		t.Fatalf("old receipt survived verified cutoff: %+v", event)
	}
	fresh := old
	fresh.MessageTS = "2.100000001"
	freshRef := ref
	freshRef.Recipient.Source.Slack = fresh
	request.Sequence++
	request.Authority.Event, request.Authority.Freshness = freshRef, fresh
	apply(request)
	if event := state.Assignments[key].Events[freshRef]; event.State != assignment.EventQueued {
		t.Fatalf("fresh receipt was held after reassignment: %+v", event)
	}
}

func TestRetiredOnlyDoesNotScheduleDetail(t *testing.T) {
	retired := assignment.FenceKey{Member: member, Role: assignment.Reviewer, Target: pr}
	active := retired
	active.Target.Number++
	server := serveForge(t, func(path string) (int, forgeFixture) {
		if path != "/pulls/28" {
			t.Errorf("unexpected detail path %s", path)
		}
		return http.StatusOK, forgeFixture{Number: active.Target.Number, State: Open, Head: "head", Order: 2}
	})
	for seq := uint64(1); seq <= 3; seq++ {
		interests := []DetailInterest{{Scope: retired}, {Scope: active, ActiveBinding: true}, {Scope: active, PendingClaim: true}}
		targets := DetailTargets(interests)
		if len(targets) != 1 || targets[0] != active {
			t.Fatalf("detail targets = %+v", targets)
		}
		if detail := readDetail(t, server, detailRead(targets[0].Target, seq)); !detail.Fields.State.Verified() {
			t.Fatal("active sibling did not progress")
		}
		interests[0].FreshRequest = true
		targets = DetailTargets(interests)
		if len(targets) != 2 || targets[0] != retired {
			t.Fatal("fresh request failed to renew a detail interest")
		}
	}
}

func paginate[T any](ctx context.Context, cursor Cursor, limit int,
	fetch func(context.Context, PageRequest) (Page[T], error), captured *[]T,
) (Cursor, error) {
	return ScanPages(ctx, cursor, limit, fetch, func(_ Cursor, page Page[T], _ Cursor) error {
		*captured = append(*captured, page.Rows...)
		return nil
	})
}
