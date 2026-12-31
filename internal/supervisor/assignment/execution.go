package assignment

import (
	"slices"
	"time"
)

type Reservation struct {
	Assignment     AssignmentKey
	Generation     Generation
	Version        Version
	Nonce          Digest
	Revision       Revision
	Grant          GrantRevision
	Source         EventRef
	SlackAuthority EventRef `json:",omitzero"`
	Binding        PRBinding
	Events         []EventRef
	Attempt        uint64
	Sandbox        string
	Boot           string
	Checkout       string
	Lease          Digest
}

type AttemptState string

const (
	AttemptReserved     AttemptState = "reserved"
	AttemptStarting     AttemptState = "starting"
	AttemptLocalStarted AttemptState = "local-started"
	AttemptRunning      AttemptState = "running"
	AttemptRejected     AttemptState = "rejected-before-start"
	AttemptAmbiguous    AttemptState = "ambiguous"
	AttemptFinished     AttemptState = "finished"
)

type Attempt struct {
	Reservation      Reservation
	State            AttemptState
	Reason           string
	Process          string
	Native           string
	Result           TurnState
	Evidence         map[AttemptState]Digest
	Progress         Digest
	Review           *ReviewTurnEvidence `json:",omitempty"`
	RetiredUncertain Digest              `json:",omitzero"`
	Superseded       bool                `json:",omitempty"`
}

// ReviewTurnEvidence retains the pre-start baseline for an exact attempt.
// Nil inventories are unavailable. Empty inventories are complete reads.
type ReviewTurnEvidence struct {
	Started           time.Time
	ReviewIDs         []int64
	Discussion        []ForgeKey
	VerdictResolution Digest
}

func (a Attempt) authorized() bool {
	return a.Evidence[AttemptStarting] != (Digest{})
}

// DeliveryUnresolved reports whether an already authorized attempt may still
// settle this exact event. Its authority to make assignment progress is separate.
func (row Assignment) DeliveryUnresolved(event Event) bool {
	for _, a := range row.Attempts {
		switch a.State {
		case AttemptStarting, AttemptLocalStarted, AttemptRunning, AttemptAmbiguous:
			if a.authorized() && a.includes(event) {
				return true
			}
		}
	}
	return false
}

func (a Attempt) includes(event Event) bool {
	return event.Generation == a.Reservation.Generation && event.Revision == a.Reservation.Revision &&
		slices.Contains(a.Reservation.Events, event.Ref)
}

func (a Attempt) ReviewVerificationPending() bool {
	return a.State == AttemptFinished && a.Result == TurnFinished && a.Review != nil &&
		a.Review.ReviewIDs != nil && !a.Review.Started.IsZero() && a.Review.VerdictResolution == (Digest{})
}

type Reserve struct{ Reservation Reservation }

func (Reserve) assignmentInput() {}

func (r reduction) reserve(reservation Reservation) error {
	if !reservation.Assignment.Valid() || reservation.Generation == 0 || reservation.Version == 0 ||
		reservation.Nonce == (Digest{}) || reservation.Attempt == 0 || len(reservation.Events) == 0 ||
		reservation.Sandbox == "" || reservation.Boot == "" || reservation.Checkout == "" || reservation.Lease == (Digest{}) {
		return ErrInvalid
	}
	row := r.assignment(reservation.Assignment)
	id := reservation.LaunchID()
	if previous, ok := row.Attempts[id]; ok {
		if sameReservation(previous.Reservation, reservation) {
			return nil
		}
		return ErrConflict
	}
	if row.Version != reservation.Version || !row.matches(reservation) {
		return ErrStale
	}
	if err := r.canExecute(row); err != nil {
		return err
	}
	if row.hasOverlap() {
		return ErrHeld
	}
	if err := row.checkEvents(reservation.Events); err != nil {
		return err
	}
	for _, attempt := range row.Attempts {
		if attempt.Reservation.Nonce == reservation.Nonce {
			return ErrConflict
		}
	}
	reservation.Events = slices.Clone(reservation.Events)
	row.Attempts[id] = Attempt{Reservation: reservation, State: AttemptReserved}
	return r.writeAssignment(row)
}

func (row Assignment) matches(reservation Reservation) bool {
	return row.active() && row.Key == reservation.Assignment && row.Generation == reservation.Generation &&
		row.Revision == reservation.Revision && row.Grant == reservation.Grant &&
		row.Authority == reservation.Source && row.SlackAuthority == reservation.SlackAuthority && row.Binding == reservation.Binding
}

func (row Assignment) checkEvents(refs []EventRef) error {
	seen := map[EventRef]bool{}
	for _, ref := range refs {
		event := row.Events[ref]
		if seen[ref] || event.SourceHeld || event.State != EventQueued || event.Generation != row.Generation || event.Revision != row.Revision {
			return ErrStale
		}
		seen[ref] = true
	}
	return nil
}

func (r reduction) canExecute(row Assignment) error {
	if row.Turn == TurnBlocked || row.Events[row.Authority].SourceHeld || !r.fence(row.Key.Fence()).permitsCurrent() {
		return ErrHeld
	}
	return r.checkParent(row)
}

// Launch is the final durable authorization. Proof refers to fresh verified
// source, role, checkout, lease, identity, control and worker evidence. The
// runner must serialize this change with revocation through actual process start.
type Launch struct {
	Reservation  Reservation
	Version      Version
	FenceVersion Version
	Proof        Digest
	Review       *ReviewTurnEvidence `json:",omitempty"`
}

func (Launch) assignmentInput() {}

func (r reduction) launch(input Launch) error {
	reservation := input.Reservation
	if !reservation.Assignment.Valid() || input.Proof == (Digest{}) ||
		input.Review != nil && (reservation.Assignment.Role != Reviewer || reservation.Assignment.Phase != Implementation ||
			input.Review.Discussion == nil || !input.Review.Started.IsZero() || input.Review.VerdictResolution != (Digest{})) {
		return ErrInvalid
	}
	row := r.assignment(reservation.Assignment)
	attempt, ok := row.Attempts[reservation.LaunchID()]
	if !ok || row.Version != input.Version || !row.matches(reservation) ||
		attempt.State != AttemptReserved || !sameReservation(attempt.Reservation, reservation) {
		return ErrStale
	}
	fence := r.fence(row.Key.Fence())
	if fence.Version != input.FenceVersion {
		return ErrStale
	}
	if err := r.canExecute(row); err != nil {
		return err
	}
	if err := row.checkEvents(reservation.Events); err != nil {
		return err
	}
	// The attempt being released is the only overlap permitted here.
	delete(row.Attempts, reservation.LaunchID())
	if row.hasOverlap() {
		return ErrHeld
	}
	attempt.State = AttemptStarting
	attempt.Evidence = map[AttemptState]Digest{AttemptStarting: input.Proof}
	if input.Review != nil {
		baseline := *input.Review
		baseline.ReviewIDs = slices.Clone(baseline.ReviewIDs)
		baseline.Discussion = slices.Clone(baseline.Discussion)
		attempt.Review = &baseline
	}
	row.Attempts[reservation.LaunchID()] = attempt
	return r.writeAssignment(row)
}

func sameReservation(a, b Reservation) bool {
	return a.Assignment == b.Assignment && a.Generation == b.Generation && a.Version == b.Version &&
		a.Nonce == b.Nonce && a.Revision == b.Revision && a.Grant == b.Grant &&
		a.Source == b.Source && a.SlackAuthority == b.SlackAuthority && a.Binding == b.Binding && slices.Equal(a.Events, b.Events) &&
		a.Attempt == b.Attempt && a.Sandbox == b.Sandbox && a.Boot == b.Boot && a.Checkout == b.Checkout && a.Lease == b.Lease
}

// AttemptUpdate carries positive evidence for the exact attempt. MayProgress
// requires independently verified role completion or resumable-turn evidence.
type AttemptUpdate struct {
	Assignment   AssignmentKey
	ID           LaunchID
	Status       AttemptState
	Proof        Digest
	Reason       string
	Process      string
	Native       string
	Result       TurnState
	MayProgress  bool
	Retryable    bool
	Effects      []EffectIntent
	Review       *ReviewTurnEvidence `json:",omitempty"`
	VerifyReview bool                `json:",omitempty"`
}

func (AttemptUpdate) assignmentInput() {}

func (r reduction) attempt(input AttemptUpdate) error {
	if !input.Assignment.Valid() || input.ID == (LaunchID{}) || input.Proof == (Digest{}) {
		return ErrInvalid
	}
	if input.Review != nil && (input.Status != AttemptFinished || input.VerifyReview ||
		input.Assignment.Role != Reviewer || input.Assignment.Phase != Implementation || input.Review.Started.IsZero() ||
		input.Review.VerdictResolution != (Digest{}) || input.MayProgress && input.Result != TurnWaiting) {
		return ErrInvalid
	}
	if input.Retryable && input.Status != AttemptRejected {
		return ErrInvalid
	}
	row := r.assignment(input.Assignment)
	attempt, ok := row.Attempts[input.ID]
	if !ok {
		return ErrStale
	}
	if input.Process != "" && attempt.Process != "" && input.Process != attempt.Process ||
		input.Native != "" && attempt.Native != "" && input.Native != attempt.Native {
		return ErrConflict
	}
	if input.VerifyReview {
		return r.verifyReviewAttempt(row, attempt, input)
	}
	if input.Review != nil && attempt.Review != nil &&
		(!slices.Equal(input.Review.ReviewIDs, attempt.Review.ReviewIDs) ||
			(input.Review.ReviewIDs == nil) != (attempt.Review.ReviewIDs == nil) ||
			!slices.Equal(input.Review.Discussion, attempt.Review.Discussion) ||
			(input.Review.Discussion == nil) != (attempt.Review.Discussion == nil)) {
		return ErrConflict
	}
	if previous, already := attempt.Evidence[input.Status]; already {
		if previous == input.Proof {
			return nil
		}
		return ErrConflict
	}
	if !legalAttemptUpdate(attempt, input) {
		return ErrStale
	}
	attempt.Evidence = copyMap(attempt.Evidence)
	attempt.Evidence[input.Status] = input.Proof
	attempt.State, attempt.Reason = input.Status, input.Reason
	if input.Native != "" {
		attempt.Native = input.Native
	}
	if input.Process != "" {
		attempt.Process = input.Process
	}
	attempt.Result = input.Result
	if input.Review != nil {
		baseline := *input.Review
		baseline.ReviewIDs = slices.Clone(baseline.ReviewIDs)
		baseline.Discussion = slices.Clone(baseline.Discussion)
		attempt.Review = &baseline
	}
	row.Attempts[input.ID] = attempt
	switch input.Status {
	case AttemptRejected:
		if !input.Retryable || attempt.Superseded && attempt.Reservation.Revision != row.Revision {
			row.ack(attempt, input.Proof, EventRejected, input.Reason)
		}
	case AttemptRunning, AttemptFinished:
		row.ack(attempt, input.Proof, EventDelivered, "")
	}
	if input.Status == AttemptFinished && input.MayProgress && !attempt.Superseded && row.matches(attempt.Reservation) &&
		row.currentSources(attempt.Reservation.Events) && r.canExecute(row) == nil {
		attempt.Progress = input.Proof
		row.Attempts[input.ID] = attempt
		row.Turn = input.Result
		row.BlockResolution = Digest{}
		for _, intent := range input.Effects {
			if err := row.addEffect(attempt, intent); err != nil {
				return err
			}
		}
	}
	return r.writeAssignment(row)
}

// Settle provider verification separately from the durable terminal worker
// receipt. An older success cannot replace progress after another turn used
// the same checkout or after the assignment changed.
func (r reduction) verifyReviewAttempt(row Assignment, attempt Attempt, input AttemptUpdate) error {
	if input.Status != AttemptFinished || input.Result != TurnFinished || input.Native == "" ||
		attempt.State != AttemptFinished || attempt.Result != input.Result || attempt.Native != input.Native ||
		attempt.Review == nil || attempt.Review.ReviewIDs == nil || input.Process != "" || len(input.Effects) != 0 {
		return ErrInvalid
	}
	if existing := attempt.Review.VerdictResolution; existing != (Digest{}) {
		if existing == input.Proof {
			return nil
		}
		return ErrConflict
	}
	baseline := *attempt.Review
	baseline.VerdictResolution = input.Proof
	attempt.Review = &baseline
	if input.MayProgress && !attempt.Superseded && row.matches(attempt.Reservation) && row.currentSources(attempt.Reservation.Events) &&
		r.canExecute(row) == nil && !row.laterStarted(attempt.Reservation.Attempt) {
		attempt.Progress = input.Proof
		row.Turn = TurnFinished
		row.BlockResolution = Digest{}
	}
	row.Attempts[input.ID] = attempt
	return r.writeAssignment(row)
}

func (row Assignment) laterStarted(ordinal uint64) bool {
	for _, a := range row.Attempts {
		if a.Reservation.Attempt > ordinal && (a.Process != "" || a.Native != "") {
			return true
		}
	}
	return false
}

func (row Assignment) ack(attempt Attempt, proof Digest, state EventState, reason string) {
	for _, ref := range attempt.Reservation.Events {
		event := row.Events[ref]
		if event.Generation != attempt.Reservation.Generation || event.Revision != attempt.Reservation.Revision ||
			event.State == EventDelivered {
			continue
		}
		if event.State != EventQueued && (!attempt.authorized() || state == EventRejected && event.Receipt != (Digest{})) {
			continue
		}
		event.State, event.Reason, event.Receipt = state, reason, proof
		row.Events[ref] = event
	}
}

func (row Assignment) currentSources(refs []EventRef) bool {
	for _, ref := range refs {
		event := row.Events[ref]
		if event.Generation != row.Generation || event.Revision != row.Revision || event.State != EventDelivered || event.SourceHeld {
			return false
		}
	}
	return true
}

func legalAttemptUpdate(attempt Attempt, input AttemptUpdate) bool {
	if attempt.RetiredUncertain != (Digest{}) {
		return false
	}
	switch input.Status {
	case AttemptRejected:
		return input.Reason != "" && (attempt.State == AttemptReserved ||
			(attempt.State == AttemptStarting || attempt.State == AttemptAmbiguous) && attempt.Process == "" && attempt.Native == "")
	case AttemptLocalStarted:
		return input.Process != "" && (attempt.State == AttemptStarting || attempt.State == AttemptAmbiguous)
	case AttemptRunning:
		return input.Native != "" && (attempt.State == AttemptStarting || attempt.State == AttemptLocalStarted || attempt.State == AttemptAmbiguous)
	case AttemptAmbiguous:
		return input.Reason != "" && (attempt.State == AttemptStarting || attempt.State == AttemptLocalStarted || attempt.State == AttemptRunning)
	case AttemptFinished:
		switch input.Result {
		case TurnWaiting, TurnFinished, TurnBlocked:
			return (input.Native != "" || attempt.Native != "") && (attempt.State == AttemptRunning ||
				attempt.State == AttemptStarting || attempt.State == AttemptLocalStarted || attempt.State == AttemptAmbiguous)
		}
	}
	return false
}

type ProtectionKind string

const (
	Claim              ProtectionKind = "claim"
	SavedVerdict       ProtectionKind = "saved-verdict"
	Publication        ProtectionKind = "publication"
	UncertainExecution ProtectionKind = "uncertain-execution"
)

type Protection struct {
	Kind       ProtectionKind
	Generation Generation
	Proof      Digest
	Resolution Digest
}

type ProtectionUpdate struct {
	Assignment AssignmentKey
	ID         Digest
	Protection Protection
}

func (ProtectionUpdate) assignmentInput() {}

func (r reduction) protect(input ProtectionUpdate) error {
	p := input.Protection
	if !input.Assignment.Valid() || input.ID == (Digest{}) || p.Proof == (Digest{}) {
		return ErrInvalid
	}
	switch p.Kind {
	case Claim, SavedVerdict, Publication, UncertainExecution:
	default:
		return ErrInvalid
	}
	row := r.assignment(input.Assignment)
	if p.Generation > row.Generation {
		return ErrStale
	}
	if previous, ok := row.Protections[input.ID]; ok {
		if previous == p {
			return nil
		}
		if previous.Kind != p.Kind || previous.Generation != p.Generation || previous.Proof != p.Proof ||
			previous.Resolution != (Digest{}) || p.Resolution == (Digest{}) {
			return ErrConflict
		}
	}
	row.Protections[input.ID] = p
	return r.writeAssignment(row)
}

// ResolveBlock carries a verified resolution tied to the exact blocked row.
// The triggering event still needs authorization before it can be reserved.
type ResolveBlock struct {
	Assignment AssignmentKey
	Generation Generation
	Version    Version
	Proof      Digest
}

func (ResolveBlock) assignmentInput() {}

func (r reduction) resolveBlock(input ResolveBlock) error {
	if !input.Assignment.Valid() || input.Proof == (Digest{}) {
		return ErrInvalid
	}
	row := r.assignment(input.Assignment)
	if !row.active() || row.Generation != input.Generation || row.Version != input.Version || row.Turn != TurnBlocked {
		return ErrStale
	}
	row.Turn, row.BlockResolution = TurnWaiting, input.Proof
	return r.writeAssignment(row)
}
