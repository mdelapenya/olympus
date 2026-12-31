package assignment

import (
	"errors"
	"maps"
	"math"
)

type Generation uint64
type Version uint64

var (
	ErrInvalid   = errors.New("invalid assignment input")
	ErrConflict  = errors.New("conflicting assignment data")
	ErrStale     = errors.New("stale assignment input")
	ErrHeld      = errors.New("assignment held")
	ErrExhausted = errors.New("assignment counter exhausted")
)

type EventState string

const (
	EventPending   EventState = "pending"
	EventRejected  EventState = "rejected"
	EventQueued    EventState = "queued"
	EventDelivered EventState = "delivered"
)

type Event struct {
	Ref            EventRef
	Sequence       uint64
	Generation     Generation
	Revision       Revision
	State          EventState
	Reason         string
	Receipt        Digest
	SourceHeld     bool
	AuthorityProof Digest
}

type TurnState string

const (
	TurnWaiting  TurnState = "waiting"
	TurnFinished TurnState = "finished"
	TurnBlocked  TurnState = "blocked"
)

type Assignment struct {
	Key             AssignmentKey
	Version         Version
	Generation      Generation
	Retired         bool
	Subscription    bool
	Grant           GrantRevision
	Revision        Revision
	RevisionOrder   uint64
	Binding         PRBinding
	Turn            TurnState
	BlockResolution Digest
	Authority       EventRef
	SlackAuthority  EventRef `json:",omitzero"`
	Events          map[EventRef]Event
	Attempts        map[LaunchID]Attempt
	Protections     map[Digest]Protection
	Effects         map[EffectID]Effect
	PlanLinks       map[Generation]PlanLink
	Parent          PlanParent
}

type State struct {
	Assignments map[AssignmentKey]Assignment
	Fences      map[FenceKey]Fence
}

type VersionSet struct {
	Assignments map[AssignmentKey]Version
	Fences      map[FenceKey]Version
}

// Delta supplies full upserts for changed aggregates and a version for each
// aggregate read. Version zero requires absence. Do not write a failed delta.
type Delta struct {
	Expect      VersionSet
	Assignments map[AssignmentKey]Assignment
	Fences      map[FenceKey]Fence
}

type Input interface{ assignmentInput() }

type reduction struct {
	current State
	delta   Delta
}

func Reduce(current State, input Input) (Delta, error) {
	r := reduction{current: current, delta: Delta{
		Expect:      VersionSet{map[AssignmentKey]Version{}, map[FenceKey]Version{}},
		Assignments: map[AssignmentKey]Assignment{},
		Fences:      map[FenceKey]Fence{},
	}}
	var err error
	switch input := input.(type) {
	case Observation:
		err = r.observe(input)
	case Cutoff:
		err = r.cutoff(input)
	case Request:
		err = r.request(input, PlanParent{})
	case RevisionUpdate:
		err = r.revise(input)
	case Reserve:
		err = r.reserve(input.Reservation)
	case Launch:
		err = r.launch(input)
	case AttemptUpdate:
		err = r.attempt(input)
	case RecoverLaunch:
		err = r.recoverLaunch(input)
	case ResolveBlock:
		err = r.resolveBlock(input)
	case ProtectionUpdate:
		err = r.protect(input)
	case EffectUpdate:
		err = r.effect(input)
	case PlanApproval:
		err = r.approve(input)
	case PlanInvalidation:
		err = r.invalidatePlan(input)
	case LinkedFollowup:
		err = r.linkedFollowup(input)
	default:
		err = ErrInvalid
	}
	if err != nil {
		return Delta{}, err
	}
	return r.delta, nil
}

func (r reduction) assignment(key AssignmentKey) Assignment {
	if row, ok := r.delta.Assignments[key]; ok {
		return row
	}
	row := r.current.Assignments[key]
	r.delta.Expect.Assignments[key] = row.Version
	row.Key = key
	row.Events = copyMap(row.Events)
	row.Attempts = copyMap(row.Attempts)
	row.Protections = copyMap(row.Protections)
	row.Effects = copyMap(row.Effects)
	row.PlanLinks = copyMap(row.PlanLinks)
	return row
}

func (r reduction) fence(key FenceKey) Fence {
	if row, ok := r.delta.Fences[key]; ok {
		return row
	}
	row := r.current.Fences[key]
	r.delta.Expect.Fences[key] = row.Version
	row.Key = key
	row.Observations = copyMap(row.Observations)
	row.Barriers = copyMap(row.Barriers)
	return row
}

func copyMap[K comparable, V any](original map[K]V) map[K]V {
	result := make(map[K]V, len(original))
	maps.Copy(result, original)
	return result
}

func (r reduction) writeAssignment(row Assignment) error {
	version := r.delta.Expect.Assignments[row.Key]
	if version == math.MaxUint64 {
		return ErrExhausted
	}
	row.Version = version + 1
	r.delta.Assignments[row.Key] = row
	return nil
}

func (r reduction) writeFence(row Fence) error {
	version := r.delta.Expect.Fences[row.Key]
	if version == math.MaxUint64 {
		return ErrExhausted
	}
	row.Version = version + 1
	r.delta.Fences[row.Key] = row
	return nil
}

func (row Assignment) active() bool {
	return row.Generation > 0 && !row.Retired
}

func (row Assignment) hasOverlap() bool {
	for _, protection := range row.Protections {
		if protection.Resolution == (Digest{}) {
			return true
		}
	}
	for _, attempt := range row.Attempts {
		switch attempt.State {
		case AttemptReserved, AttemptStarting, AttemptLocalStarted, AttemptRunning, AttemptAmbiguous:
			return true
		}
	}
	for _, effect := range row.Effects {
		if effect.State == EffectDispatched || effect.State == EffectAmbiguous {
			return true
		}
	}
	return false
}

func (row Assignment) cancelUnstarted(reason string, eventState EventState) {
	for id, attempt := range row.Attempts {
		if attempt.Reservation.Generation != row.Generation {
			continue
		}
		if attempt.State == AttemptReserved {
			attempt.State = AttemptRejected
			attempt.Reason = reason
		} else if attempt.authorized() {
			attempt.Superseded = true
		}
		row.Attempts[id] = attempt
	}
	for ref, event := range row.Events {
		if event.State == EventQueued && event.Generation == row.Generation {
			event.State = eventState
			event.Reason = reason
			row.Events[ref] = event
		}
	}
	for id, effect := range row.Effects {
		if effect.State == EffectPending && effect.Key.Generation == row.Generation {
			effect.State = EffectCancelled
			row.Effects[id] = effect
		}
	}
}

// proveRejections attaches the verified fact for the cancellation. A launch
// authorized before cancellation can still settle its exact event.
func (row Assignment) proveRejections(reason string, proof Digest) {
	for ref, event := range row.Events {
		if event.Generation == row.Generation && event.State == EventRejected && event.Reason == reason && event.Receipt == (Digest{}) {
			event.Receipt = proof
			row.Events[ref] = event
		}
	}
}
