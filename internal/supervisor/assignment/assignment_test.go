package assignment

import (
	"errors"
	"maps"
	"math"
	"reflect"
	"testing"
)

var (
	reviewer = MemberKey{"site", "reviewer"}
	author   = MemberKey{"site", "author"}
	repo     = RepoKey{"github.com", 101}
	review   = AssignmentKey{reviewer, Reviewer, Implementation, Subject{repo, PR, 12}}
	plan     = AssignmentKey{reviewer, Reviewer, Plan, Subject{repo, Issue, 12}}
	impl     = AssignmentKey{author, Author, Implementation, plan.Target}
)

func evidence(n byte) Digest { return Digest{n} }

func slackRequest(key AssignmentKey, stamp string) Request {
	slack := SlackKey{"workspace", "channel", "1.1", stamp}
	return Request{Sequence: 1, RevisionOrder: 1, Authority: Authority{
		State: Allow, Assignment: key, Proof: evidence(1), Grant: GrantRevision(evidence(2)),
		Revision: Revision{Head: "head"}, Freshness: slack,
		Event: EventRef{RecipientKey{key.Member, SourceKey{Slack: slack}}, evidence(3)},
	}}
}

func membership(key AssignmentKey, seq uint64, status Membership) Observation {
	return Observation{
		Scope: key.Fence(), Key: ObservationKey{"detail", seq}, OrderDomain: "canonical",
		Order: seq, Status: status, Proof: evidence(4),
	}
}

func bound(t *testing.T, state State, fact Observation, ts string) Cutoff {
	t.Helper()
	stamp, err := ParseSlackStamp(ts)
	if err != nil {
		t.Fatal(err)
	}
	return Cutoff{
		Scope: fact.Scope, Barrier: fact.Key, Epoch: state.Fences[fact.Scope].Barriers[fact.Key].Epoch,
		Workspace: "workspace", Upper: stamp, Issuer: "clock", Proof: evidence(5),
	}
}

func step(t *testing.T, state *State, input Input) Delta {
	t.Helper()
	delta, err := Reduce(*state, input)
	if err != nil {
		t.Fatalf("%T: %v", input, err)
	}
	for key, version := range delta.Expect.Assignments {
		if state.Assignments[key].Version != version {
			t.Fatalf("assignment %v: wrong expected version", key)
		}
	}
	for key, version := range delta.Expect.Fences {
		if state.Fences[key].Version != version {
			t.Fatalf("fence %v: wrong expected version", key)
		}
	}
	state.Assignments = copyMap(state.Assignments)
	state.Fences = copyMap(state.Fences)
	maps.Copy(state.Assignments, delta.Assignments)
	maps.Copy(state.Fences, delta.Fences)
	return delta
}

func assertEvent(t *testing.T, state State, request Request, expected EventState, reason string) {
	t.Helper()
	event := state.Assignments[request.Authority.Assignment].Events[request.Authority.Event]
	if event.State != expected || event.Reason != reason {
		t.Fatalf("event = %v/%q, want %v/%q", event.State, event.Reason, expected, reason)
	}
}

func assertUnchanged(t *testing.T, delta Delta) {
	t.Helper()
	if len(delta.Assignments) != 0 || len(delta.Fences) != 0 {
		t.Fatal("duplicate observation or event wrote state")
	}
}

func reserveFor(state State, request Request, nonce byte) Reservation {
	row := state.Assignments[request.Authority.Assignment]
	return Reservation{
		Assignment: row.Key, Generation: row.Generation, Version: row.Version, Nonce: evidence(nonce),
		Revision: row.Revision, Grant: row.Grant, Source: row.Authority, Binding: row.Binding, Events: []EventRef{request.Authority.Event},
		Attempt: 1, Sandbox: "sandbox", Boot: "boot", Checkout: "/work", Lease: evidence(6),
	}
}

func launchFor(state State, reservation Reservation) Launch {
	return Launch{
		Reservation: reservation, Version: state.Assignments[reservation.Assignment].Version,
		FenceVersion: state.Fences[reservation.Assignment.Fence()].Version, Proof: evidence(7),
	}
}

func TestDelayedNegativeFencesWithoutSession(t *testing.T) {
	for _, order := range []string{"removal then reopen", "reopen then removal"} {
		t.Run(order, func(t *testing.T) {
			var state State
			remove := membership(review, 2, Removed)
			reopen := membership(review, 3, Present)
			if order == "removal then reopen" {
				step(t, &state, remove)
				step(t, &state, reopen)
			} else {
				step(t, &state, reopen)
				step(t, &state, remove)
			}
			assertUnchanged(t, step(t, &state, remove))
			if len(state.Assignments) != 0 {
				t.Fatal("retirement manufactured an assignment")
			}
			old := slackRequest(review, "2.1")
			step(t, &state, old)
			assertEvent(t, state, old, EventPending, "retirement-cutoff-unverified")
			step(t, &state, bound(t, state, remove, "2.10"))
			step(t, &state, old)
			assertEvent(t, state, old, EventRejected, "before-retirement-cutoff")
			fresh := slackRequest(review, "2.100000001")
			step(t, &state, fresh)
			assertEvent(t, state, fresh, EventQueued, "")
			assertUnchanged(t, step(t, &state, fresh))
			if state.Assignments[review].Generation != 1 || state.Fences[remove.Scope].Epoch != 1 {
				t.Fatal("fresh request or retirement advanced an epoch more than once")
			}
		})
	}
}

func TestRemovalEpisodesKeepFirstCutoff(t *testing.T) {
	var state State
	first := membership(review, 2, Closed)
	step(t, &state, first)
	cutoff := bound(t, state, first, "10.1")
	step(t, &state, cutoff)
	secondRead := membership(review, 4, Removed)
	step(t, &state, secondRead)
	fence := state.Fences[first.Scope]
	if fence.Epoch != 1 || fence.Barriers[first.Key].Cutoff != cutoff {
		t.Fatal("same nonmember episode shifted cutoff")
	}
	step(t, &state, membership(review, 3, Present))
	fence = state.Fences[first.Scope]
	if fence.Epoch != 2 || fence.Barriers[first.Key].Cutoff != cutoff ||
		fence.Barriers[secondRead.Key].Cutoff != (Cutoff{}) {
		t.Fatal("late reassignment failed to separate removal episodes")
	}
	step(t, &state, membership(review, 5, Present))
	request := slackRequest(review, "11.1")
	step(t, &state, request)
	assertEvent(t, state, request, EventPending, "retirement-cutoff-unverified")
	step(t, &state, bound(t, state, secondRead, "11.11"))
	step(t, &state, request)
	assertEvent(t, state, request, EventRejected, "before-retirement-cutoff")
}

func TestRetirePlaceholderPreservesConflictingEvidence(t *testing.T) {
	for _, protection := range []ProtectionKind{"", Claim, SavedVerdict, Publication, UncertainExecution} {
		t.Run(string(protection), func(t *testing.T) {
			var state State
			old := slackRequest(review, "2.1")
			step(t, &state, old)
			if protection != "" {
				step(t, &state, ProtectionUpdate{review, evidence(10), Protection{Kind: protection, Generation: 1, Proof: evidence(11)}})
			}
			removed := membership(review, 1, Removed)
			step(t, &state, removed)
			step(t, &state, bound(t, state, removed, "3.1"))
			step(t, &state, membership(review, 2, Present))
			fresh := slackRequest(review, "4.1")
			step(t, &state, fresh)
			row := state.Assignments[review]
			if protection == "" {
				assertEvent(t, state, fresh, EventQueued, "")
				if row.Generation != 2 || !row.Subscription {
					t.Fatal("unused retired placeholder did not release its slot")
				}
			} else {
				assertEvent(t, state, fresh, EventPending, "execution-or-publication-unresolved")
				if row.Protections[evidence(10)].Kind != protection || row.Subscription || !row.Retired {
					t.Fatal("retirement changed protected evidence or subscription")
				}
				step(t, &state, ProtectionUpdate{review, evidence(10), Protection{
					Kind: protection, Generation: 1, Proof: evidence(11), Resolution: evidence(12),
				}})
				step(t, &state, fresh)
				assertEvent(t, state, fresh, EventQueued, "")
			}
		})
	}
}

func TestLaunchAndRevocationOrdering(t *testing.T) {
	for _, startFirst := range []bool{false, true} {
		name := "retirement wins"
		if startFirst {
			name = "launch wins"
		}
		t.Run(name, func(t *testing.T) {
			var state State
			initial := slackRequest(review, "2.1")
			step(t, &state, initial)
			ticket := reserveFor(state, initial, 13)
			step(t, &state, Reserve{ticket})
			launch := launchFor(state, ticket)
			if startFirst {
				step(t, &state, launch)
			}
			removed := membership(review, 1, Removed)
			step(t, &state, removed)
			step(t, &state, bound(t, state, removed, "3.1"))
			step(t, &state, membership(review, 2, Present))
			if _, err := Reduce(state, launch); !errors.Is(err, ErrStale) {
				t.Fatalf("old launch should be stale, got %v", err)
			}
			if startFirst {
				effect := EffectIntent{EffectKey{Assignment: review, Generation: 1, Action: "publish",
					Destination: Destination{Member: reviewer, Provider: "forge", Target: "pr"},
					Events:      ticket.Events, Revision: ticket.Revision}, evidence(14)}
				step(t, &state, AttemptUpdate{Assignment: review, ID: ticket.LaunchID(), Status: AttemptFinished,
					Proof: evidence(15), Native: "native-id", Result: TurnFinished, MayProgress: true, Effects: []EffectIntent{effect}})
				row := state.Assignments[review]
				if row.Attempts[ticket.LaunchID()].Native != "native-id" || len(row.Effects) != 0 ||
					row.Turn == TurnFinished || row.Subscription {
					t.Fatal("retired result did not preserve evidence or tried to publish")
				}
			} else if state.Assignments[review].Attempts[ticket.LaunchID()].State != AttemptRejected {
				t.Fatal("retirement did not cancel an unstarted reservation")
			}
			fresh := slackRequest(review, "4.1")
			step(t, &state, fresh)
			assertEvent(t, state, fresh, EventQueued, "")
			next := reserveFor(state, fresh, 16)
			step(t, &state, Reserve{next})
			if next.LaunchID() == ticket.LaunchID() {
				t.Fatal("launch identity survived a generation change")
			}
		})
	}
}

func TestRejectedAndAmbiguousAttemptRecovery(t *testing.T) {
	var state State
	a := slackRequest(review, "2.1")
	step(t, &state, a)
	first := reserveFor(state, a, 17)
	step(t, &state, Reserve{first})
	step(t, &state, launchFor(state, first))
	rejected := AttemptUpdate{Assignment: review, ID: first.LaunchID(), Status: AttemptRejected,
		Proof: evidence(18), Reason: "pre-start-verification-failed"}
	step(t, &state, rejected)
	assertUnchanged(t, step(t, &state, rejected))
	assertEvent(t, state, a, EventRejected, rejected.Reason)
	b := slackRequest(review, "3.1")
	step(t, &state, b)
	second := reserveFor(state, b, 19)
	step(t, &state, Reserve{second})
	step(t, &state, launchFor(state, second))
	step(t, &state, AttemptUpdate{Assignment: review, ID: second.LaunchID(), Status: AttemptAmbiguous,
		Proof: evidence(20), Reason: "lost-start-response"})
	c := slackRequest(review, "4.1")
	step(t, &state, c)
	if _, err := Reduce(state, Reserve{reserveFor(state, c, 21)}); !errors.Is(err, ErrHeld) {
		t.Fatalf("ambiguous start did not hold overlap: %v", err)
	}
	step(t, &state, AttemptUpdate{Assignment: review, ID: second.LaunchID(), Status: AttemptFinished,
		Proof: evidence(22), Native: "execution", Result: TurnWaiting, MayProgress: true})
	assertEvent(t, state, b, EventDelivered, "")
	step(t, &state, Reserve{reserveFor(state, c, 21)})
}

func TestRevisionAndSourceChangesFenceRelease(t *testing.T) {
	var state State
	request := slackRequest(review, "2.1")
	step(t, &state, request)
	old := reserveFor(state, request, 23)
	step(t, &state, Reserve{old})
	oldLaunch := launchFor(state, old)
	next := request.Authority.Revision
	next.Head = "second-head"
	step(t, &state, RevisionUpdate{Assignment: review, Generation: 1, Sequence: 2,
		Revision: next, Grant: request.Authority.Grant, Proof: evidence(24)})
	if _, err := Reduce(state, oldLaunch); !errors.Is(err, ErrStale) {
		t.Fatalf("old head released: %v", err)
	}
	assertEvent(t, state, request, EventRejected, "revision-superseded")
	request = slackRequest(review, "3.1")
	request.Authority.Revision, request.RevisionOrder = next, 2
	step(t, &state, request)
	ticket := reserveFor(state, request, 25)
	step(t, &state, Reserve{ticket})
	launch := launchFor(state, ticket)
	edited := request
	edited.Sequence++
	edited.Authority.Event.Revision = evidence(26)
	edited.Authority.State, edited.Authority.Reason = Hold, "exact-source-unverified"
	step(t, &state, edited)
	if _, err := Reduce(state, launch); !errors.Is(err, ErrStale) {
		t.Fatalf("superseded source released: %v", err)
	}
	assertUnchanged(t, step(t, &state, request))
	if state.Assignments[review].Generation != 1 {
		t.Fatal("head/source change mutated the authority generation")
	}
}

func TestPlanApprovalRequiresSeparateAuthorGrant(t *testing.T) {
	var state State
	planning := slackRequest(plan, "2.1")
	planning.Authority.Revision = Revision{Base: "main", Plan: evidence(27)}
	step(t, &state, planning)
	approval := PlanApproval{
		Parent: PlanParent{plan, 1}, Proposal: evidence(27), Base: "main", Approval: evidence(28), Sequence: 1,
		WaitingReason: "implementation-grant-missing",
	}
	step(t, &state, approval)
	link := state.Assignments[plan].PlanLinks[1]
	if link.ChildGeneration != 0 || link.WaitingReason != approval.WaitingReason {
		t.Fatal("approval alone authorized implementation")
	}
	work := Request{
		Sequence: 1, RevisionOrder: 1, Authority: Authority{
			State: Allow, Assignment: impl, Revision: planning.Authority.Revision,
			Proof: evidence(29), Grant: GrantRevision(evidence(30)), Event: EventRef{
				RecipientKey{impl.Member, SourceKey{Forge: ForgeKey{repo, ForgeIssueComment, 31}}}, evidence(32),
			},
		},
	}
	self := work
	self.Authority.Assignment.Member = reviewer
	self.Authority.Event.Recipient.Member = reviewer
	bad := approval
	bad.Implementation = &self
	if _, err := Reduce(state, bad); !errors.Is(err, ErrInvalid) {
		t.Fatalf("plan reviewer acquired authorship: %v", err)
	}
	approval.Implementation = &work
	step(t, &state, approval)
	assertEvent(t, state, work, EventQueued, "")
	assertUnchanged(t, step(t, &state, approval))
	ticket := reserveFor(state, work, 33)
	step(t, &state, Reserve{ticket})
	launch := launchFor(state, ticket)
	proposal := Revision{Base: "main", Plan: evidence(34)}
	step(t, &state, RevisionUpdate{Assignment: plan, Generation: 1, Sequence: 2,
		Revision: proposal, Grant: planning.Authority.Grant, Proof: evidence(35)})
	if _, err := Reduce(state, launch); !errors.Is(err, ErrStale) {
		t.Fatalf("previous proposal released: %v", err)
	}
	if state.Assignments[impl].Subscription {
		t.Fatal("superseded proposal left an active subscription")
	}
	updated := work
	updated.Authority.Revision, updated.RevisionOrder = proposal, 2
	updated.Authority.Event.Revision, updated.Sequence = evidence(36), 2
	approval.Proposal, approval.Sequence, approval.Approval = proposal.Plan, 2, evidence(37)
	approval.Implementation = &updated
	step(t, &state, approval)
	if state.Assignments[impl].Generation != 1 || state.Assignments[plan].PlanLinks[1].ChildGeneration != 1 {
		t.Fatal("new approval allocated a second linked activation")
	}
	ticket = reserveFor(state, updated, 38)
	reserved := step(t, &state, Reserve{ticket})
	if reserved.Expect.Assignments[plan] != state.Assignments[plan].Version {
		t.Fatal("linked reservation CAS omitted the parent plan")
	}
	step(t, &state, launchFor(state, ticket))
}

func TestIndependentRepositoryAndUnorderedEvidence(t *testing.T) {
	var state State
	remove := membership(review, 2, Closed)
	step(t, &state, remove)
	step(t, &state, bound(t, state, remove, "3.1"))
	otherRepo := review
	otherRepo.Target.Repo.ID++
	otherRequest := slackRequest(otherRepo, "2.1")
	step(t, &state, otherRequest)
	assertEvent(t, state, otherRequest, EventQueued, "")
	present := membership(review, 3, Present)
	present.OrderDomain = "secondary"
	step(t, &state, present)
	request := slackRequest(review, "4.1")
	step(t, &state, request)
	assertEvent(t, state, request, EventPending, "membership-unverified")
	freshDetail := membership(review, 4, Present)
	freshDetail.Reconciles = []ObservationKey{present.Key}
	step(t, &state, freshDetail)
	step(t, &state, request)
	assertEvent(t, state, request, EventQueued, "")
}

func TestAttemptEffectEvidenceSurvivesRetirement(t *testing.T) {
	var state State
	request := slackRequest(review, "2.1")
	step(t, &state, request)
	ticket := reserveFor(state, request, 39)
	step(t, &state, Reserve{ticket})
	step(t, &state, launchFor(state, ticket))
	effect := EffectIntent{EffectKey{Assignment: review, Action: "publish", Generation: 1,
		Destination: Destination{Member: reviewer, Provider: "forge", Target: "pr"},
		Events:      ticket.Events, Revision: ticket.Revision}, evidence(40)}
	result := AttemptUpdate{Assignment: review, ID: ticket.LaunchID(), Status: AttemptFinished,
		Proof: evidence(41), Native: "native-id", Result: TurnFinished, MayProgress: true,
		Effects: []EffectIntent{effect}}
	step(t, &state, result)
	assertUnchanged(t, step(t, &state, result))
	step(t, &state, EffectUpdate{review, effect.Key.ID(), EffectDispatched, evidence(42)})
	remove := membership(review, 2, Removed)
	step(t, &state, remove)
	step(t, &state, bound(t, state, remove, "3.1"))
	step(t, &state, membership(review, 3, Present))
	fresh := slackRequest(review, "4.1")
	step(t, &state, fresh)
	assertEvent(t, state, fresh, EventPending, "execution-or-publication-unresolved")
	step(t, &state, EffectUpdate{review, effect.Key.ID(), EffectConfirmed, evidence(43)})
	step(t, &state, fresh)
	assertEvent(t, state, fresh, EventQueued, "")
	row := state.Assignments[review]
	if row.Effects[effect.Key.ID()].Proof != evidence(43) || row.Attempts[ticket.LaunchID()].Evidence[AttemptFinished] != result.Proof {
		t.Fatal("new generation lost previous publication or execution evidence")
	}
}

func TestReducerIsPureAndVersionExhaustionHolds(t *testing.T) {
	var state State
	request := slackRequest(review, "2.1")
	step(t, &state, request)
	ticket := reserveFor(state, request, 44)
	before := state.Assignments[review]
	delta, err := Reduce(state, Reserve{ticket})
	if err != nil {
		t.Fatal(err)
	}
	replay, err := Reduce(state, Reserve{ticket})
	if err != nil || !reflect.DeepEqual(delta, replay) || len(before.Attempts) != 0 {
		t.Fatal("pure reduction changed input or generated different output")
	}
	row := state.Assignments[review]
	row.Version = math.MaxUint64
	state.Assignments[review] = row
	if _, err := Reduce(state, slackRequest(review, "3.1")); !errors.Is(err, ErrExhausted) {
		t.Fatalf("row version wrapped: %v", err)
	}
}

func TestStableIdentityAndTimestampPrecision(t *testing.T) {
	a, err := ParseSlackStamp("0002.1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseSlackStamp("2.100000000")
	if err != nil || a.Compare(b) != 0 || a.Raw == b.Raw {
		t.Fatal("timestamp comparison lost precision or raw identity")
	}
	first, second := slackRequest(review, a.Raw), slackRequest(review, b.Raw)
	if first.Authority.Event.ID() == second.Authority.Event.ID() {
		t.Fatal("equivalent times collided as Slack message identities")
	}
	for _, raw := range []string{"0", "0.0", "1.", ".1", "-1.0", "1.+1", "1.1234567890", "253402300800.1", "9999999999999999999.1"} {
		if _, err := ParseSlackStamp(raw); err == nil {
			t.Fatalf("accepted malformed or out-of-range timestamp %q", raw)
		}
	}
	one := review
	two := review
	one.Member = MemberKey{"a:b", "c"}
	two.Member = MemberKey{"a", "b:c"}
	if one.ID() == two.ID() {
		t.Fatal("distinct length-prefixed identity tuples collided")
	}
	key := EffectKey{Assignment: review, Generation: 1, Events: []EventRef{first.Authority.Event, second.Authority.Event}}
	swapped := key
	swapped.Events = []EventRef{second.Authority.Event, first.Authority.Event}
	if key.ID() == swapped.ID() {
		t.Fatal("effect identity lost trigger ordering")
	}
}

func TestBlockedTurnRequiresVerifiedResolution(t *testing.T) {
	var state State
	first := slackRequest(review, "2.1")
	step(t, &state, first)
	ticket := reserveFor(state, first, 45)
	step(t, &state, Reserve{ticket})
	step(t, &state, launchFor(state, ticket))
	step(t, &state, AttemptUpdate{Assignment: review, ID: ticket.LaunchID(), Status: AttemptFinished,
		Proof: evidence(46), Native: "native-id", Result: TurnBlocked, MayProgress: true})
	followup := slackRequest(review, "3.1")
	step(t, &state, followup)
	if _, err := Reduce(state, Reserve{reserveFor(state, followup, 47)}); !errors.Is(err, ErrHeld) {
		t.Fatalf("ordinary follow-up bypassed the blocker: %v", err)
	}
	row := state.Assignments[review]
	step(t, &state, ResolveBlock{review, row.Generation, row.Version, evidence(48)})
	step(t, &state, Reserve{reserveFor(state, followup, 47)})
}

func TestOriginalSourceChangeFencesFollowupResult(t *testing.T) {
	var state State
	original := slackRequest(review, "2.1")
	step(t, &state, original)
	followup := slackRequest(review, "3.1")
	step(t, &state, followup)
	ticket := reserveFor(state, followup, 49)
	step(t, &state, Reserve{ticket})
	step(t, &state, launchFor(state, ticket))
	edited := original
	edited.Sequence++
	edited.Authority.Event.Revision = evidence(50)
	step(t, &state, edited)
	effect := EffectIntent{EffectKey{Assignment: review, Action: "publish", Generation: 1,
		Destination: Destination{Member: reviewer, Provider: "forge", Target: "pr"},
		Events:      ticket.Events, Revision: ticket.Revision}, evidence(51)}
	step(t, &state, AttemptUpdate{Assignment: review, ID: ticket.LaunchID(), Status: AttemptFinished,
		Proof: evidence(52), Native: "native-id", Result: TurnFinished, MayProgress: true,
		Effects: []EffectIntent{effect}})
	assertEvent(t, state, followup, EventDelivered, "")
	row := state.Assignments[review]
	if row.Authority != edited.Authority.Event || row.Turn == TurnFinished || len(row.Effects) != 0 {
		t.Fatal("late follow-up result used superseded original authority")
	}
}

func TestOriginalSourceChangeReleasesUnstartedFollowup(t *testing.T) {
	var state State
	original := slackRequest(review, "2.1")
	step(t, &state, original)
	followup := slackRequest(review, "3.1")
	step(t, &state, followup)
	first := reserveFor(state, followup, 53)
	step(t, &state, Reserve{first})
	edited := original
	edited.Sequence++
	edited.Authority.Event.Revision = evidence(54)
	step(t, &state, edited)
	if state.Assignments[review].Attempts[first.LaunchID()].State != AttemptRejected {
		t.Fatal("replacement source stranded a provably unstarted reservation")
	}
	step(t, &state, Reserve{reserveFor(state, followup, 55)})
}
