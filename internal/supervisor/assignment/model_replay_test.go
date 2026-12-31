package assignment

import (
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"reflect"
	"slices"
	"strconv"
	"testing"
)

type replayStep struct {
	scope int
	kind  string
	id    int
	arg   int
}

// replayModel uses integer timestamps, observation order, request IDs and ticket
// numbers. Conversion to provider keys and reducer inputs stays in the driver.
type replayModel struct {
	rowVersion, fenceVersion int
	generation               int
	retired                  bool
	head, revisionOrder      int
	source                   int
	turn                     TurnState
	facts                    map[int]Membership
	barriers                 map[int]replayBarrier
	events                   map[int]replayEvent
	attempts                 map[int]replayAttempt
}

type replayBarrier struct{ epoch, upper int }

type replayEvent struct {
	state            EventState
	reason           string
	generation, head int
	receipt          Digest
}

type replayAttempt struct {
	status          AttemptState
	ticket          replayTicket
	ambiguousProof  bool
	authorized      bool
	superseded      bool
	publishedIntent EffectState
}

type replayTicket struct{ generation, head, source, version, event int }

func newReplayModel() replayModel {
	return replayModel{
		facts: map[int]Membership{}, barriers: map[int]replayBarrier{},
		events: map[int]replayEvent{}, attempts: map[int]replayAttempt{},
	}
}

func (m replayModel) active() bool { return m.generation != 0 && !m.retired }

func (m replayModel) overlap() bool {
	for _, a := range m.attempts {
		if a.status == AttemptReserved || a.status == AttemptStarting || a.status == AttemptAmbiguous {
			return true
		}
	}
	return false
}

func (m replayModel) membershipReady() bool {
	latest := 0
	for order := range m.facts {
		latest = max(latest, order)
	}
	return latest == 0 || m.facts[latest] == Present
}

func (m replayModel) cancelQueued(disposition EventState, reason string) {
	for id, event := range m.events {
		if event.state == EventQueued {
			event.state, event.reason = disposition, reason
			m.events[id] = event
		}
	}
	for id, attempt := range m.attempts {
		if attempt.status == AttemptReserved {
			attempt.status = AttemptRejected
		} else if attempt.authorized && attempt.ticket.generation == m.generation {
			attempt.superseded = true
		}
		if attempt.publishedIntent == EffectPending {
			attempt.publishedIntent = EffectCancelled
		}
		m.attempts[id] = attempt
	}
}

// A positive observation partitions the ordered negative facts into episodes.
// Each episode has one durable barrier, including episodes discovered late.
func (m *replayModel) observe(id int, fact Membership) error {
	if previous, found := m.facts[id]; found {
		if previous == fact {
			return nil
		}
		return ErrConflict
	}
	m.facts[id] = fact
	m.fenceVersion++
	before := len(m.barriers)
	var episode []int
	for _, order := range slices.Sorted(maps.Keys(m.facts)) {
		if m.facts[order] == Present {
			m.coverEpisode(episode)
			episode = nil
		} else {
			episode = append(episode, order)
		}
	}
	m.coverEpisode(episode)
	if before != len(m.barriers) && m.active() {
		m.retired = true
		m.cancelQueued(EventRejected, "retired")
		m.rowVersion++
	}
	return nil
}

func (m replayModel) coverEpisode(episode []int) {
	if len(episode) == 0 {
		return
	}
	for _, order := range episode {
		if m.barriers[order].epoch != 0 {
			return
		}
	}
	m.barriers[episode[0]] = replayBarrier{epoch: len(m.barriers) + 1}
}

func (m *replayModel) request(id, head int) {
	event := m.events[id]
	if event.state == EventRejected || event.state == EventDelivered {
		return
	}
	for _, attempt := range m.attempts {
		if (attempt.status == AttemptStarting || attempt.status == AttemptAmbiguous) &&
			attempt.ticket.event == id && attempt.ticket.generation == event.generation && attempt.ticket.head == event.head {
			return
		}
	}
	next := event
	next.state, next.reason = EventQueued, ""
	for _, barrier := range m.barriers {
		if barrier.upper == 0 {
			next.state, next.reason = EventPending, "retirement-cutoff-unverified"
			break
		}
		if id <= barrier.upper {
			next.state, next.reason = EventRejected, "before-retirement-cutoff"
		}
	}

	if next.state == EventQueued {
		switch {
		case !m.membershipReady():
			next.state, next.reason = EventPending, "membership-unverified"
		case m.active() && m.head != head:
			next.state, next.reason = EventPending, "authority-or-revision-changed"
		case !m.active() && m.overlap():
			next.state, next.reason = EventPending, "execution-or-publication-unresolved"
		default:
			if !m.active() {
				m.generation++
				m.retired = false
				m.head, m.revisionOrder, m.source, m.turn = head, 1, id, ""
			}
			next.generation, next.head = m.generation, m.head
		}
	}
	if next != event {
		m.events[id] = next
		m.rowVersion++
	}
}

func (m *replayModel) apply(s replayStep, ticket replayTicket) error {
	switch s.kind {
	case "present", "removed", "closed":
		return m.observe(s.id, Membership(s.kind))
	case "seal":
		barrier := m.barriers[s.id]
		switch {
		case barrier.epoch == 0:
			return ErrStale
		case barrier.upper == s.arg:
			return nil
		case barrier.upper != 0:
			return ErrConflict
		}
		barrier.upper = s.arg
		m.barriers[s.id] = barrier
		m.fenceVersion++
	case "request":
		m.request(s.id, s.arg)
	case "head":
		switch {
		case !m.active():
			return ErrStale
		case s.id < m.revisionOrder || s.id == m.revisionOrder && s.arg == m.head:
			return nil
		case s.id == m.revisionOrder:
			return ErrConflict
		}
		if s.arg != m.head {
			inFlight := map[int]bool{}
			for _, a := range m.attempts {
				if a.authorized && a.ticket.generation == m.generation && a.ticket.head == m.head &&
					(a.status == AttemptStarting || a.status == AttemptAmbiguous) {
					inFlight[a.ticket.event] = true
				}
			}
			m.cancelQueued(EventPending, "revision-superseded")
			for id, event := range m.events {
				if event.generation == m.generation && event.state == EventPending &&
					event.reason == "revision-superseded" && !inFlight[id] {
					event.state, event.receipt = EventRejected, replayProof(s.id, 9)
					m.events[id] = event
				}
			}
		}
		m.head, m.revisionOrder = s.arg, s.id
		m.rowVersion++
	case "reserve":
		if _, exists := m.attempts[s.id]; exists {
			return nil
		}
		if !m.active() || ticket.version != m.rowVersion || !m.matches(ticket) {
			return ErrStale
		}
		if m.overlap() {
			return ErrHeld
		}
		event := m.events[ticket.event]
		if event.state != EventQueued || event.generation != m.generation || event.head != m.head {
			return ErrStale
		}
		m.attempts[s.id] = replayAttempt{status: AttemptReserved, ticket: ticket}
		m.rowVersion++
	case "launch":
		if s.arg == 3 {
			return ErrInvalid
		}
		attempt := m.attempts[s.id]
		if s.arg != 0 || !m.matches(ticket) || attempt.status != AttemptReserved {
			return ErrStale
		}
		attempt.status, attempt.authorized = AttemptStarting, true
		m.attempts[s.id] = attempt
		m.rowVersion++
	case "ambiguous", "finish":
		return m.result(s, ticket)
	default:
		panic("unknown replay step " + s.kind)
	}
	return nil
}

func (m replayModel) matches(ticket replayTicket) bool {
	return m.active() && ticket.generation == m.generation && ticket.head == m.head && ticket.source == m.source
}

func (m *replayModel) result(s replayStep, ticket replayTicket) error {
	attempt := m.attempts[s.id]
	if s.kind == "ambiguous" && attempt.ambiguousProof || s.kind == "finish" && attempt.status == AttemptFinished {
		return nil
	}
	if attempt.status != AttemptStarting && !(s.kind == "finish" && attempt.status == AttemptAmbiguous) {
		return ErrStale
	}
	if s.kind == "ambiguous" {
		attempt.status, attempt.ambiguousProof = AttemptAmbiguous, true
	} else {
		attempt.status = AttemptFinished
		event := m.events[ticket.event]
		if attempt.authorized && event.generation == ticket.generation && event.head == ticket.head &&
			event.state != EventDelivered {
			event.state, event.reason, event.receipt = EventDelivered, "", replayProof(s.id, 4)
			m.events[ticket.event] = event
		}
		if !attempt.superseded && m.matches(ticket) && event.state == EventDelivered {
			m.turn = TurnFinished
			attempt.publishedIntent = EffectPending
		}
	}
	m.attempts[s.id] = attempt
	m.rowVersion++
	return nil
}

type replayDriver struct {
	key     AssignmentKey
	tickets map[int]replayTicket
}

func replayProof(id int, kind byte) Digest { return Digest{kind, byte(id), byte(id >> 8)} }

func replayHead(n int) Revision {
	if n == 0 {
		return Revision{}
	}
	return Revision{Head: fmt.Sprintf("head-%d", n)}
}

func replayOrder(n int) ObservationKey { return ObservationKey{"detail", uint64(n)} }

var replayGrant = GrantRevision(Digest{1})

func (d replayDriver) event(id int) EventRef {
	if id == 0 {
		return EventRef{}
	}
	source := SlackKey{"workspace", "channel", "1.1", fmt.Sprintf("%d.1", id)}
	return EventRef{RecipientKey{d.key.Member, SourceKey{Slack: source}}, replayProof(id, 1)}
}

func (d replayDriver) reservation(id int, ticket replayTicket) Reservation {
	return Reservation{
		Assignment: d.key, Generation: Generation(max(1, ticket.generation)), Version: Version(max(1, ticket.version)),
		Nonce: replayProof(id, 2), Revision: replayHead(ticket.head), Grant: replayGrant, Source: d.event(ticket.source),
		Events: []EventRef{d.event(ticket.event)}, Attempt: uint64(id), Sandbox: "sandbox", Boot: "boot", Checkout: "/work",
		Lease: replayProof(id, 3),
	}
}

func (d replayDriver) intent(id int, reservation Reservation) EffectIntent {
	return EffectIntent{EffectKey{
		Assignment: d.key, Generation: reservation.Generation, Action: "notice",
		Destination: Destination{Member: d.key.Member, Provider: "slack", Target: strconv.Itoa(id)},
		Events:      reservation.Events, Revision: reservation.Revision,
	}, replayProof(id, 5)}
}

func (d replayDriver) input(m replayModel, s replayStep, ticket replayTicket) Input {
	switch s.kind {
	case "present", "removed", "closed":
		return Observation{Scope: d.key.Fence(), Key: replayOrder(s.id), OrderDomain: "provider",
			Order: uint64(s.id), Status: Membership(s.kind), Proof: replayProof(s.id, 6)}
	case "seal":
		// Different textual precision from the Slack request at the equality boundary.
		return Cutoff{Scope: d.key.Fence(), Barrier: replayOrder(s.id), Epoch: uint64(m.barriers[s.id].epoch),
			Workspace: "workspace", Upper: SlackStamp{Raw: fmt.Sprintf("%d.100", s.arg), Sec: int64(s.arg), Nsec: 100_000_000},
			Issuer: "clock", Proof: replayProof(s.id, 7)}
	case "request":
		event := d.event(s.id)
		return Request{Sequence: 1, RevisionOrder: 1, Authority: Authority{State: Allow, Assignment: d.key, Event: event,
			Revision: replayHead(s.arg), Grant: replayGrant, Proof: replayProof(s.id, 8), Freshness: event.Recipient.Source.Slack}}
	case "head":
		return RevisionUpdate{Assignment: d.key, Generation: Generation(m.generation), Sequence: uint64(s.id),
			Grant: replayGrant, Revision: replayHead(s.arg), Proof: replayProof(s.id, 9)}
	case "reserve":
		return Reserve{d.reservation(s.id, ticket)}
	case "launch":
		launch := Launch{Reservation: d.reservation(s.id, ticket), Version: Version(m.rowVersion),
			FenceVersion: Version(m.fenceVersion), Proof: replayProof(s.id, 10)}
		switch s.arg {
		case 1:
			launch.Version = differentReplayVersion(m.rowVersion)
		case 2:
			launch.FenceVersion = differentReplayVersion(m.fenceVersion)
		case 3:
			launch.Proof = Digest{}
		}
		return launch
	case "ambiguous":
		return AttemptUpdate{Assignment: d.key, ID: d.reservation(s.id, ticket).LaunchID(), Status: AttemptAmbiguous,
			Proof: replayProof(s.id, 11), Reason: "start outcome unknown"}
	case "finish":
		reservation := d.reservation(s.id, ticket)
		return AttemptUpdate{Assignment: d.key, ID: reservation.LaunchID(), Status: AttemptFinished,
			Proof: replayProof(s.id, 4), Native: "native-id", Result: TurnFinished, MayProgress: true,
			Effects: []EffectIntent{d.intent(s.id, reservation)}}
	default:
		panic("unknown replay step " + s.kind)
	}
}

func differentReplayVersion(current int) Version {
	if current == 0 {
		return 1
	}
	return Version(current - 1)
}

func (d replayDriver) compare(m replayModel, state State) error {
	row := state.Assignments[d.key]
	fence := state.Fences[d.key.Fence()]
	if int(row.Version) != m.rowVersion || int(fence.Version) != m.fenceVersion {
		return fmt.Errorf("versions row/fence %d/%d, want %d/%d", row.Version, fence.Version, m.rowVersion, m.fenceVersion)
	}
	if int(row.Generation) != m.generation || row.Retired != m.retired || row.Subscription != m.active() ||
		row.Turn != m.turn || row.Revision != replayHead(m.head) || int(row.RevisionOrder) != m.revisionOrder ||
		row.Authority != d.event(m.source) {
		return fmt.Errorf("authority generation=%d retired=%t subscribed=%t head=%s order=%d turn=%s, want generation=%d retired=%t subscribed=%t head=%s order=%d turn=%s",
			row.Generation, row.Retired, row.Subscription, row.Revision.Head, row.RevisionOrder, row.Turn,
			m.generation, m.retired, m.active(), replayHead(m.head).Head, m.revisionOrder, m.turn)
	}
	if int(fence.Epoch) != len(m.barriers) || len(fence.Barriers) != len(m.barriers) || len(fence.Observations) != len(m.facts) {
		return fmt.Errorf("fence epoch=%d barriers=%d facts=%d, want %d/%d/%d",
			fence.Epoch, len(fence.Barriers), len(fence.Observations), len(m.barriers), len(m.barriers), len(m.facts))
	}
	for _, id := range slices.Sorted(maps.Keys(m.barriers)) {
		want := m.barriers[id]
		got := fence.Barriers[replayOrder(id)]
		if int(got.Epoch) != want.epoch || int(got.Cutoff.Upper.Sec) != want.upper {
			return fmt.Errorf("barrier %d epoch/upper %d/%d, want %d/%d", id, got.Epoch, got.Cutoff.Upper.Sec, want.epoch, want.upper)
		}
	}
	if len(row.Events) != len(m.events) || len(row.Attempts) != len(m.attempts) {
		return fmt.Errorf("event/attempt counts %d/%d, want %d/%d", len(row.Events), len(row.Attempts), len(m.events), len(m.attempts))
	}
	for _, id := range slices.Sorted(maps.Keys(m.events)) {
		event := row.Events[d.event(id)]
		got := replayEvent{event.State, event.Reason, int(event.Generation), 0, event.Receipt}
		want := m.events[id]
		if event.Revision == replayHead(want.head) {
			got.head = want.head
		} else {
			got.head = -1
		}
		if got != want {
			return fmt.Errorf("event %d = %+v, want %+v", id, got, want)
		}
	}
	effects := 0
	for _, id := range slices.Sorted(maps.Keys(m.attempts)) {
		want := m.attempts[id]
		reservation := d.reservation(id, want.ticket)
		got := row.Attempts[reservation.LaunchID()]
		if !reflect.DeepEqual(got.Reservation, reservation) || got.State != want.status || got.Superseded != want.superseded ||
			(got.Evidence[AttemptStarting] != (Digest{})) != want.authorized ||
			(got.Evidence[AttemptAmbiguous] != (Digest{})) != want.ambiguousProof {
			return fmt.Errorf("attempt %d = %s, want %s (reservation or evidence may differ)", id, got.State, want.status)
		}
		if want.publishedIntent != "" {
			effects++
			intent := d.intent(id, reservation)
			if got := row.Effects[intent.Key.ID()]; got.State != want.publishedIntent || !reflect.DeepEqual(got.EffectIntent, intent) {
				return fmt.Errorf("attempt %d effect = %s, want %s (intent may differ)", id, got.State, want.publishedIntent)
			}
		}
	}
	if len(row.Effects) != effects {
		return fmt.Errorf("effects = %d, want %d", len(row.Effects), effects)
	}
	return nil
}

func replayTrace(trace []replayStep) (int, error) {
	models := []replayModel{newReplayModel(), newReplayModel()}
	drivers := make([]replayDriver, len(models))
	for i := range drivers {
		key := AssignmentKey{MemberKey{"site", "reviewer"}, Reviewer, Implementation, Subject{RepoKey{"github.com", uint64(101 + i)}, PR, 12}}
		drivers[i] = replayDriver{key, map[int]replayTicket{}}
	}
	state := State{map[AssignmentKey]Assignment{}, map[FenceKey]Fence{}}
	for i, s := range trace {
		m, d := &models[s.scope], drivers[s.scope]
		ticket, found := d.tickets[s.id]
		if s.kind == "reserve" && !found {
			ticket = replayTicket{m.generation, m.head, m.source, m.rowVersion, s.arg}
			d.tickets[s.id] = ticket
		}
		input := d.input(*m, s, ticket)
		want := m.apply(s, ticket)
		delta, err := Reduce(state, input)
		if !errors.Is(err, want) {
			return i, fmt.Errorf("outcome %v, want %v", err, want)
		}
		if err != nil && !reflect.DeepEqual(delta, Delta{}) {
			return i, fmt.Errorf("failed input returned a delta")
		}
		for key, version := range delta.Expect.Assignments {
			if state.Assignments[key].Version != version {
				return i, fmt.Errorf("wrong assignment read version")
			}
		}
		for key, version := range delta.Expect.Fences {
			if state.Fences[key].Version != version {
				return i, fmt.Errorf("wrong fence read version")
			}
		}
		for key := range delta.Assignments {
			if _, read := delta.Expect.Assignments[key]; !read || key != d.key {
				return i, fmt.Errorf("assignment write without matching read or scope")
			}
		}
		for key := range delta.Fences {
			if _, read := delta.Expect.Fences[key]; !read || key != d.key.Fence() {
				return i, fmt.Errorf("fence write without matching read or scope")
			}
		}
		maps.Copy(state.Assignments, delta.Assignments)
		maps.Copy(state.Fences, delta.Fences)
		for j := range drivers {
			if err := drivers[j].compare(models[j], state); err != nil {
				return i, fmt.Errorf("scope %d: %w", j, err)
			}
		}
	}
	return -1, nil
}

func generatedAssignmentReplay(seed int64) []replayStep {
	rng := rand.New(rand.NewSource(seed))
	stream := func(scope int) []replayStep {
		var events []replayStep
		add := func(kind string, id, arg int) {
			events = append(events, replayStep{scope, kind, id, arg})
		}
		if rng.Intn(2) == 0 {
			// Classify a previously unseen request after removal, even when
			// reopen arrived before the negative observation.
			early := []replayStep{{scope, "removed", 1, 0}, {scope, "present", 2, 0}}
			rng.Shuffle(len(early), func(i, j int) { early[i], early[j] = early[j], early[i] })
			events = append(events, early...)
			add("request", 2, 1)
			add("seal", 1, 2)
			add("request", 2, 1)
		}
		add("present", 9, 0)
		add("request", 3, 1)
		add("request", 3, 1)
		add("reserve", 1, 3)
		add("reserve", 1, 3)
		for _, bad := range rng.Perm(3) {
			add("launch", 1, bad+1)
		}
		race := []replayStep{{scope, "removed", 11, 0}, {scope, "present", 14, 0}, {scope, "launch", 1, 0}}
		rng.Shuffle(len(race), func(i, j int) { race[i], race[j] = race[j], race[i] })
		events = append(events, race...)
		add("removed", 11, 0)
		add("seal", 11, 4)
		add("seal", 11, 4)
		add("seal", 11, 5)
		add("closed", 13, 0)
		add("request", 4, 1)
		add("present", 12, 0)
		add("request", 5, 1)
		add("seal", 13, 5)
		add("request", 5, 1)
		add("ambiguous", 1, 0)
		add("request", 6, 1)
		add("finish", 1, 0)
		add("finish", 1, 0)
		add("ambiguous", 1, 0)
		add("request", 6, 1)
		add("reserve", 2, 6)
		if rng.Intn(2) == 0 {
			add("launch", 2, 0)
		}
		add("head", 3, 2)
		add("head", 3, 2)
		add("head", 3, 3)
		add("head", 2, 1)
		add("launch", 2, 0)
		add("finish", 2, 0)
		add("request", 7, 2)
		add("reserve", 3, 7)
		add("launch", 3, 0)
		add("launch", 3, 0)
		add("finish", 3, 0)
		add("head", 4, 3)
		return events
	}
	left, right := stream(0), stream(1)
	var trace []replayStep
	for len(left)+len(right) > 0 {
		if rng.Intn(len(left)+len(right)) < len(left) {
			trace, left = append(trace, left[0]), left[1:]
		} else {
			trace, right = append(trace, right[0]), right[1:]
		}
	}
	return trace
}

func TestAssignmentModelReplay(t *testing.T) {
	for seed := int64(0); seed < 32; seed++ {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			trace := generatedAssignmentReplay(seed)
			index, err := replayTrace(trace)
			if err == nil {
				t.Logf("%d transitions checked", len(trace))
				return
			}
			// Remove steps until no single deletion reproduces the same mismatch.
			small := slices.Clone(trace[:index+1])
			for i := 0; i < len(small); {
				candidate := slices.Delete(slices.Clone(small), i, i+1)
				if _, mismatch := replayTrace(candidate); mismatch != nil && mismatch.Error() == err.Error() {
					small, i = candidate, 0
				} else {
					i++
				}
			}
			t.Fatalf("seed %d, step %d %+v: %v\nminimized trace: %+v", seed, index, trace[index], err, small)
		})
	}
}
