package assignment

// LaunchRecoveryAction records an administrative decision about an exact
// reservation. It cannot itself authorize a release or verify a role outcome.
type LaunchRecoveryAction string

const (
	RecordLaunchStarted     LaunchRecoveryAction = "record-started"
	RecordLaunchFinished    LaunchRecoveryAction = "record-finished"
	ConfirmLaunchNotStarted LaunchRecoveryAction = "confirm-not-started"
	RetireLaunchUncertain   LaunchRecoveryAction = "retire-uncertain"
	RetiredUncertainReason                       = "operator-retired-uncertain"
)

// RecoverLaunch consumes evidence already verified by the selected owner.
// A retirement digest references the audit record committed with the fence.
type RecoverLaunch struct {
	Assignment AssignmentKey
	ID         LaunchID
	Generation Generation
	Version    Version
	Action     LaunchRecoveryAction
	Proof      Digest
	Audit      Digest
	Native     string
	Result     TurnState
}

func (RecoverLaunch) assignmentInput() {}

func (r reduction) recoverLaunch(input RecoverLaunch) error {
	if !input.Assignment.Valid() || input.ID == (LaunchID{}) || input.Generation == 0 ||
		input.Version == 0 || input.Proof == (Digest{}) || input.Audit == (Digest{}) {
		return ErrInvalid
	}
	row := r.assignment(input.Assignment)
	attempt, ok := row.Attempts[input.ID]
	if !ok || row.Version != input.Version || attempt.Reservation.Generation != input.Generation ||
		attempt.RetiredUncertain != (Digest{}) {
		return ErrStale
	}
	ambiguous := attempt.State == AttemptStarting || attempt.State == AttemptLocalStarted ||
		attempt.State == AttemptRunning || attempt.State == AttemptAmbiguous
	if attempt.Native != "" && input.Native != "" && attempt.Native != input.Native {
		return ErrConflict
	}
	var evidenceState AttemptState
	switch input.Action {
	case RetireLaunchUncertain:
		if !ambiguous || input.Native != "" || input.Result != "" {
			return ErrStale
		}
		attempt.State, attempt.Reason = AttemptAmbiguous, RetiredUncertainReason
		attempt.RetiredUncertain = input.Audit
	case RecordLaunchStarted:
		if !ambiguous || input.Native == "" || input.Result != "" {
			return ErrStale
		}
		evidenceState = AttemptRunning
		attempt.State, attempt.Reason, attempt.Native = AttemptRunning, "", input.Native
		row.ack(attempt, input.Proof, EventDelivered, "")
	case RecordLaunchFinished:
		if !ambiguous && attempt.State != AttemptFinished || input.Native == "" ||
			input.Result != TurnWaiting && input.Result != TurnFinished && input.Result != TurnBlocked ||
			attempt.State == AttemptFinished && attempt.Result != input.Result {
			return ErrStale
		}
		evidenceState = AttemptFinished
		attempt.State, attempt.Reason, attempt.Native, attempt.Result = AttemptFinished, "", input.Native, input.Result
		row.ack(attempt, input.Proof, EventDelivered, "")
	case ConfirmLaunchNotStarted:
		if !ambiguous && attempt.State != AttemptReserved && attempt.State != AttemptRejected ||
			attempt.Native != "" || attempt.Evidence[AttemptRunning] != (Digest{}) || input.Native != "" || input.Result != "" {
			return ErrStale
		}
		const reason = "operator-confirmed-no-start"
		if attempt.State != AttemptRejected {
			evidenceState = AttemptRejected
		}
		attempt.State, attempt.Reason = AttemptRejected, reason
		for _, ref := range attempt.Reservation.Events {
			event := row.Events[ref]
			if event.Generation != attempt.Reservation.Generation || event.Revision != attempt.Reservation.Revision {
				continue
			}
			if event.State == EventDelivered {
				return ErrConflict
			}
			if event.State == EventQueued || event.State == EventPending {
				event.State, event.Reason, event.Receipt = EventRejected, reason, input.Proof
				row.Events[ref] = event
			}
		}
	default:
		return ErrInvalid
	}
	if evidenceState != "" {
		if prior := attempt.Evidence[evidenceState]; prior != (Digest{}) && prior != input.Proof {
			return ErrConflict
		}
		attempt.Evidence = copyMap(attempt.Evidence)
		attempt.Evidence[evidenceState] = input.Proof
	}
	row.Attempts[input.ID] = attempt
	return r.writeAssignment(row)
}
