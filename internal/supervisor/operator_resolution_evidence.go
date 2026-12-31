package supervisor

import (
	"context"
	"fmt"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

func reservedLaunchProof(a assignment.Reservation) assignment.Digest {
	return reconciliationDigest("operator-reserved-no-start", fmt.Sprintf("%x", executionBinding(a)))
}

// The request identifies evidence only. A durable writer outcome or a trusted
// exact runtime lookup supplies the actual observation.
func operatorLaunchEvidence(ctx context.Context, action assignment.LaunchRecoveryAction, a assignment.Attempt,
	proof assignment.Digest, read guestReceiptRead) (guestExecutionReceipt, error) {
	id, binding := a.Reservation.LaunchID(), executionBinding(a.Reservation)
	stored := guestExecutionReceipt{launch: id, binding: binding, proof: proof}
	if a.RetiredUncertain != (assignment.Digest{}) || proof == (assignment.Digest{}) {
		return stored, errLaunchEvidence
	}
	var want guestReceiptState
	switch action {
	case assignment.RetireLaunchUncertain:
		switch a.State {
		case assignment.AttemptStarting, assignment.AttemptLocalStarted, assignment.AttemptRunning, assignment.AttemptAmbiguous:
			if a.Evidence[a.State] == proof {
				return stored, nil
			}
		}
		return stored, errLaunchEvidence
	case assignment.RecordLaunchStarted:
		want = guestStarted
		if a.Evidence[assignment.AttemptRunning] == proof && sessionUUID.MatchString(a.Native) {
			stored.state, stored.native = want, a.Native
			return stored, nil
		}
	case assignment.RecordLaunchFinished:
		want = guestFinished
		if a.State == assignment.AttemptFinished && a.Evidence[assignment.AttemptFinished] == proof && sessionUUID.MatchString(a.Native) {
			stored.state, stored.native, stored.turn = want, a.Native, a.Result
			return stored, nil
		}
	case assignment.ConfirmLaunchNotStarted:
		want = guestNotStarted
		if a.Native != "" || a.Evidence[assignment.AttemptRunning] != (assignment.Digest{}) {
			return stored, errLaunchEvidence
		}
		if a.Process == "" && (a.State == assignment.AttemptReserved && len(a.Evidence) == 0 && proof == reservedLaunchProof(a.Reservation) ||
			a.State == assignment.AttemptRejected && a.Evidence[assignment.AttemptRejected] == proof) {
			stored.state = want
			return stored, nil
		}
	default:
		return stored, errLaunchEvidence
	}
	if read == nil {
		return stored, errLaunchEvidence
	}
	lookup, cancel := context.WithTimeout(ctx, launchWindow)
	defer cancel()
	observed, err := read(lookup, id, a.Reservation.Boot)
	if err != nil || lookup.Err() != nil || observed.launch != id || observed.binding != binding ||
		observed.proof != proof || observed.state != want ||
		(want == guestNotStarted && observed.native != "" || want != guestNotStarted && !sessionUUID.MatchString(observed.native)) {
		return stored, errLaunchEvidence
	}
	return observed, nil
}
