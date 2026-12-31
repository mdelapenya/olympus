package assignment

import (
	"crypto/sha256"
	"math"
	"slices"
)

type AuthorityState string

const (
	Allow AuthorityState = "allow"
	Deny  AuthorityState = "deny"
	Hold  AuthorityState = "hold"
)

// Authority is the verifier's decision about one exact event, action and
// revision. Evidence issue/expiry, current enrollment, sender and grant scope
// are verified outside the reducer. Reason documents a denial or pending proof.
type Authority struct {
	State      AuthorityState
	Assignment AssignmentKey
	Event      EventRef
	Revision   Revision
	Grant      GrantRevision
	Proof      Digest
	Freshness  SlackKey
	Reason     string
}

type Request struct {
	Authority      Authority
	Sequence       uint64
	RevisionOrder  uint64
	Binding        PRBinding
	SlackAuthority EventRef   `json:",omitzero"`
	Generation     Generation `json:",omitempty"`
}

func (Request) assignmentInput() {}

func (r reduction) request(input Request, parent PlanParent) error {
	auth := input.Authority
	if !auth.Assignment.Valid() || !auth.Event.Valid() || input.Sequence == 0 ||
		auth.Event.Recipient.Member != auth.Assignment.Member {
		return ErrInvalid
	}
	if forge := auth.Event.Recipient.Source.Forge; forge != (ForgeKey{}) && forge.Repo != auth.Assignment.Target.Repo {
		return ErrInvalid
	}
	if slack := auth.Event.Recipient.Source.Slack; slack != (SlackKey{}) && auth.Freshness != slack {
		return ErrInvalid
	}
	if input.SlackAuthority != (EventRef{}) && (parent == (PlanParent{}) || !input.SlackAuthority.Valid() ||
		input.SlackAuthority.Recipient.Member != auth.Assignment.Member ||
		input.SlackAuthority.Recipient.Source.Slack != auth.Freshness || !auth.Freshness.Valid()) {
		return ErrInvalid
	}
	if !validBinding(auth.Assignment, auth.Revision, input.Binding) {
		return ErrInvalid
	}
	row := r.assignment(auth.Assignment)
	if input.Generation != 0 && (!row.active() || row.Generation != input.Generation) {
		return ErrStale
	}
	event, exists := row.Events[auth.Event]
	if exists {
		if event.Sequence != input.Sequence {
			return ErrConflict
		}
		if event.State == EventRejected && (event.Reason != revisionSuperseded || auth.State == Allow) {
			return nil
		}
	} else {
		event = Event{Ref: auth.Event, Sequence: input.Sequence}
	}
	var superseded []EventRef
	var alreadyDelivered, deliveryUnresolved bool
	for ref, prior := range row.Events {
		if ref.Recipient != auth.Event.Recipient || ref == auth.Event {
			continue
		}
		switch {
		case prior.Sequence == input.Sequence:
			return ErrConflict
		case prior.Sequence > input.Sequence:
			return nil
		default:
			if reviewedFollowup(row, ref) && prior.Generation == row.Generation {
				alreadyDelivered = alreadyDelivered || prior.State == EventDelivered
				deliveryUnresolved = deliveryUnresolved || row.DeliveryUnresolved(prior)
			}
			superseded = append(superseded, ref)
		}
	}
	var proof Digest
	if auth.State != Hold {
		proof = auth.Proof
	}
	changed := false
	for _, ref := range superseded {
		changed = row.invalidateEvent(ref, auth.Event, proof) || changed
	}
	settling := row.DeliveryUnresolved(event)
	switch auth.State {
	case Hold:
		event.SourceHeld = true
		if auth.Reason == "" {
			return ErrInvalid
		}
		event.State, event.Reason = EventPending, auth.Reason
	case Deny:
		event.SourceHeld = true
		if auth.Reason == "" || auth.Proof == (Digest{}) {
			return ErrInvalid
		}
		event.State, event.Reason, event.Receipt = EventRejected, auth.Reason, auth.Proof
	case Allow:
		if auth.Proof == (Digest{}) || auth.Grant == (GrantRevision{}) ||
			input.RevisionOrder == 0 || !validRevision(auth.Assignment, auth.Revision) {
			return ErrInvalid
		}
		switch {
		case alreadyDelivered:
			event.State, event.Reason = EventRejected, "review-source-already-delivered"
			event.Receipt = auth.Proof
		case deliveryUnresolved:
			event.State, event.Reason = EventPending, "source-delivery-unresolved"
		case settling:
			// Keep the event's original revision until the authorized
			// attempt can be positively settled.
		default:
			fence := r.fence(row.Key.Fence())
			event.State, event.Reason = row.admit(fence, auth, input.RevisionOrder, input.Binding, parent)
		}
		if event.State == EventQueued && !settling {
			event.SourceHeld = false
			if parent != (PlanParent{}) {
				row.SlackAuthority, row.Authority = input.SlackAuthority, auth.Event
			} else if row.Authority.Recipient == auth.Event.Recipient {
				row.Authority = auth.Event
			}
			event.Generation = row.Generation
			event.Revision = row.Revision
		}
	default:
		return ErrInvalid
	}
	if exists && row.Events[auth.Event].State == EventDelivered && (auth.State != Allow || !settling) {
		previous := row.Events[auth.Event]
		previous.SourceHeld = event.State != EventQueued
		event = previous
	}
	if exists && row.Events[auth.Event].State == EventRejected && row.Events[auth.Event].Reason == revisionSuperseded {
		previous := row.Events[auth.Event]
		previous.SourceHeld = event.SourceHeld
		event = previous
	}
	if event.SourceHeld {
		changed = row.invalidateSourceWork(auth.Event) || changed
	}
	if event.AuthorityProof == (Digest{}) || (exists && (row.Events[auth.Event].State != event.State || row.Events[auth.Event].SourceHeld != event.SourceHeld)) {
		if auth.Proof != (Digest{}) {
			event.AuthorityProof = auth.Proof
		}
	}
	if exists && row.Events[auth.Event] == event && !changed {
		return nil
	}
	row.Events[auth.Event] = event
	return r.writeAssignment(row)
}

func reviewedFollowup(row Assignment, ref EventRef) bool {
	return row.Key.Role == Reviewer && row.Key.Phase == Implementation && row.Key.Target.Kind == PR &&
		ref.Recipient != row.Authority.Recipient && ref.Recipient.Source.Forge.Kind != ForgePR
}

func (row *Assignment) admit(fence Fence, auth Authority, order uint64, binding PRBinding, parent PlanParent) (EventState, string) {
	if len(fence.Barriers) > 0 {
		comparable, fresh := fence.fresh(auth.Freshness)
		if !comparable {
			return EventPending, "retirement-cutoff-unverified"
		}
		if !fresh {
			return EventRejected, "before-retirement-cutoff"
		}
	}
	if !fence.permitsCurrent() {
		return EventPending, "membership-unverified"
	}
	if row.active() {
		if row.Parent != parent && parent != (PlanParent{}) {
			return EventPending, "implementation-already-linked"
		}
		if row.Grant != auth.Grant || row.Revision != auth.Revision || row.Binding != binding {
			return EventPending, "authority-or-revision-changed"
		}
		if parent != (PlanParent{}) {
			row.Subscription = true
		}
		return EventQueued, ""
	}
	if auth.Event.Recipient.Source.Slack == (SlackKey{}) && parent == (PlanParent{}) {
		return EventPending, "fresh-request-required"
	}
	if row.hasOverlap() {
		return EventPending, "execution-or-publication-unresolved"
	}
	// A repeated approval may update its existing child generation. It cannot
	// restore a child that has since been retired.
	if row.Generation != 0 && parent != (PlanParent{}) && row.Parent == parent {
		return EventRejected, "linked-generation-retired"
	}
	if row.Generation == math.MaxUint64 {
		return EventPending, "generation-exhausted"
	}
	row.Generation++
	row.Retired = false
	row.Subscription = true
	row.Grant = auth.Grant
	row.Revision = auth.Revision
	row.RevisionOrder = order
	row.Binding = binding
	row.Authority = auth.Event
	row.SlackAuthority = EventRef{}
	row.Turn = ""
	row.BlockResolution = Digest{}
	row.Parent = parent
	return EventQueued, ""
}

func (row Assignment) invalidateEvent(ref, superseding EventRef, proof Digest) bool {
	before := row.Events[ref]
	event := before
	const reason = "source-revision-superseded"
	if event.State == EventPending || event.State == EventQueued {
		event.State, event.Reason = EventRejected, reason
	}
	if event.Reason == reason && event.Receipt == (Digest{}) && proof != (Digest{}) {
		encoded := keyEncoder(reason)
		encoded.assignment(row.Key)
		encoded.event(ref)
		encoded.event(superseding)
		encoded.add(proof[:])
		event.Receipt = sha256.Sum256(encoded)
	}
	event.SourceHeld = true
	row.Events[ref] = event
	return row.invalidateSourceWork(ref) || event != before
}

func (row Assignment) invalidateSourceWork(ref EventRef) bool {
	changed := false
	for id, attempt := range row.Attempts {
		reservation := attempt.Reservation
		if reservation.Source != ref && reservation.SlackAuthority != ref && !slices.Contains(reservation.Events, ref) {
			continue
		}
		if attempt.State == AttemptReserved {
			attempt.State, attempt.Reason = AttemptRejected, "source-no-longer-authorized"
		} else if attempt.authorized() && !attempt.Superseded {
			attempt.Superseded = true
		} else {
			continue
		}
		row.Attempts[id] = attempt
		changed = true
	}
	for id, effect := range row.Effects {
		if effect.State == EffectPending && (effect.Authority == ref || slices.Contains(effect.Key.Events, ref)) {
			effect.State = EffectCancelled
			row.Effects[id] = effect
			changed = true
		}
	}
	return changed
}

type RevisionUpdate struct {
	Assignment AssignmentKey
	Generation Generation
	Sequence   uint64
	Grant      GrantRevision
	Revision   Revision
	Binding    PRBinding
	Proof      Digest
}

func (RevisionUpdate) assignmentInput() {}

const revisionSuperseded = "revision-superseded"

func (r reduction) revise(input RevisionUpdate) error {
	return r.reviseOrdered(input, false, EventRef{}, false)
}

func (r reduction) reviseOrdered(input RevisionUpdate, importOrder bool, retained EventRef, replaceSource bool) error {
	if !input.Assignment.Valid() || input.Sequence == 0 || input.Proof == (Digest{}) ||
		input.Grant == (GrantRevision{}) || !validRevision(input.Assignment, input.Revision) ||
		!validBinding(input.Assignment, input.Revision, input.Binding) {
		return ErrInvalid
	}
	row := r.assignment(input.Assignment)
	if !row.active() || row.Generation != input.Generation {
		return ErrStale
	}
	fence := r.fence(row.Key.Fence())
	if !fence.permitsCurrent() {
		return ErrHeld
	}
	if !importOrder && input.Sequence < row.RevisionOrder {
		return nil
	}
	same := !replaceSource && row.Revision == input.Revision && row.Grant == input.Grant && row.Binding == input.Binding
	if !importOrder && input.Sequence == row.RevisionOrder {
		if same {
			return nil
		}
		return ErrConflict
	}
	if !same {
		row.cancelUnstarted(revisionSuperseded, EventPending)
		// A linked source replacement keeps the approval event eligible for
		// re-admission with the new exact reference after fencing old attempts.
		for ref, event := range row.Events {
			if event.Generation != row.Generation || event.State != EventPending || event.Reason != revisionSuperseded ||
				ref == retained || event.SourceHeld || row.DeliveryUnresolved(event) {
				continue
			}
			event.State, event.Receipt = EventRejected, input.Proof
			row.Events[ref] = event
		}
	}
	if row.Revision.Plan != input.Revision.Plan || row.Revision.Base != input.Revision.Base {
		if err := r.invalidateChild(row, "plan-superseded"); err != nil {
			return err
		}
	}
	row.Grant, row.Revision, row.Binding = input.Grant, input.Revision, input.Binding
	row.RevisionOrder = input.Sequence
	return r.writeAssignment(row)
}

func validRevision(key AssignmentKey, rev Revision) bool {
	switch {
	case key.Phase == Plan:
		return rev.Base != "" && rev.Plan != (Digest{})
	case key.Role == Reviewer || key.Target.Kind == PR:
		return rev.Head != ""
	default:
		return rev.Base != ""
	}
}

func validBinding(key AssignmentKey, rev Revision, binding PRBinding) bool {
	if binding == (PRBinding{}) {
		return key.Phase != Implementation || key.Role != Author || key.Target.Kind != Issue || rev.Head == ""
	}
	return key.Role == Author && key.Phase == Implementation && key.Target.Kind == Issue &&
		binding.Subject.Valid() && binding.Subject.Kind == PR && binding.Subject.Repo == key.Target.Repo &&
		binding.Head != "" && binding.Head == rev.Head && binding.Author != "" && binding.Evidence != (Digest{})
}
