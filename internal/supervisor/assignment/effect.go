package assignment

import "slices"

type EffectState string

const (
	EffectPending    EffectState = "pending"
	EffectDispatched EffectState = "dispatched"
	EffectAmbiguous  EffectState = "ambiguous"
	EffectConfirmed  EffectState = "confirmed"
	EffectCancelled  EffectState = "cancelled"
)

type EffectIntent struct {
	Key     EffectKey
	Payload Digest
}

type Effect struct {
	EffectIntent
	State     EffectState
	Proof     Digest
	Authority EventRef
	Binding   PRBinding
}

func (row Assignment) addEffect(attempt Attempt, intent EffectIntent) error {
	key := intent.Key
	reservation := attempt.Reservation
	if key.Assignment != row.Key || key.Thread != (ThreadKey{}) || key.Generation != reservation.Generation ||
		key.Revision != reservation.Revision || !slices.Equal(key.Events, reservation.Events) ||
		key.Action == "" || !key.Destination.Member.Valid() || key.Destination.Provider == "" ||
		key.Destination.Target == "" || intent.Payload == (Digest{}) {
		return ErrInvalid
	}
	id := key.ID()
	if previous, ok := row.Effects[id]; ok {
		if previous.Payload == intent.Payload {
			return nil
		}
		return ErrConflict
	}
	intent.Key.Events = slices.Clone(key.Events)
	row.Effects[id] = Effect{EffectIntent: intent, State: EffectPending, Authority: reservation.Source, Binding: reservation.Binding}
	return nil
}

// EffectUpdate records a separately verified attempt or read-back. An
// ambiguous/dispatched effect cannot be returned to pending by elapsed time.
type EffectUpdate struct {
	Assignment AssignmentKey
	ID         EffectID
	Status     EffectState
	Proof      Digest
}

func (EffectUpdate) assignmentInput() {}

func (r reduction) effect(input EffectUpdate) error {
	if !input.Assignment.Valid() || input.ID == (EffectID{}) || input.Proof == (Digest{}) {
		return ErrInvalid
	}
	row := r.assignment(input.Assignment)
	effect, ok := row.Effects[input.ID]
	if !ok {
		return ErrStale
	}
	if effect.State == input.Status {
		if effect.Proof == input.Proof {
			return nil
		}
		return ErrConflict
	}
	switch input.Status {
	case EffectDispatched:
		if effect.State != EffectPending || !row.active() || effect.Key.Generation != row.Generation ||
			effect.Key.Revision != row.Revision || effect.Authority != row.Authority || effect.Binding != row.Binding ||
			!row.currentSources(effect.Key.Events) {
			return ErrStale
		}
		if err := r.canExecute(row); err != nil {
			return err
		}
	case EffectCancelled:
		if effect.State != EffectPending {
			return ErrStale
		}
	case EffectAmbiguous:
		if effect.State != EffectDispatched {
			return ErrStale
		}
	case EffectConfirmed:
		if effect.State != EffectDispatched && effect.State != EffectAmbiguous {
			return ErrStale
		}
	default:
		return ErrInvalid
	}
	effect.State, effect.Proof = input.Status, input.Proof
	row.Effects[input.ID] = effect
	return r.writeAssignment(row)
}
