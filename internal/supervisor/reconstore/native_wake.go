package reconstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/observation"
)

// NativeWake retains the exact effects chosen for one relay recipient by a
// complete provider read. Later generations can observe the same discussion
// without inheriting these effects.
type NativeWake struct {
	Delivery DeliveryKey
	Member   assignment.MemberKey
	Target   NativeThreadTarget
	Read     ReadToken
	Effects  []assignment.EffectID
}

func (r NativeWake) Key() RecordKey {
	return key(NativeWakeRecord, (Recipient{Delivery: r.Delivery, Member: r.Member}).Key().ID)
}

func (r NativeWake) recordMember() assignment.MemberKey { return r.Member }

func (r NativeWake) valid(installation string) bool {
	if !r.Delivery.valid() || !validMember(r.Member, installation) || !r.Target.valid() ||
		r.Target.Subject != r.Delivery.Relay.Subject || !r.Read.Scope.valid() ||
		r.Read.Scope.Provider != "github" || r.Read.Scope.Endpoint != "detail" ||
		r.Read.Scope.Repository != r.Target.Subject.Repo || r.Read.Epoch == 0 || r.Read.Sequence == 0 ||
		len(r.Effects) == 0 {
		return false
	}
	for i, id := range r.Effects {
		if id == (assignment.EffectID{}) || i > 0 && bytes.Compare(r.Effects[i-1][:], id[:]) >= 0 {
			return false
		}
	}
	return true
}

func (r NativeWake) verifyReferences(load recordLookup) error {
	recipient, err := load((Recipient{Delivery: r.Delivery, Member: r.Member}).Key())
	if err != nil {
		return err
	}
	if _, ok := recipient.(Row); !ok {
		return ErrConflict
	}
	threads := make(map[assignment.ThreadKey]bool, len(r.Effects))
	for _, id := range r.Effects {
		record, err := load(ThreadEffectKey(id))
		if err != nil {
			return err
		}
		row, _ := record.(Row)
		effect, ok := row.Value.(ThreadEffect)
		if !ok || effect.Native == nil || effect.Native.Trigger != r.Target ||
			effect.Effect.Key.Thread.Member != r.Member || threads[effect.Effect.Key.Thread] {
			return ErrConflict
		}
		threads[effect.Effect.Key.Thread] = true
	}
	return nil
}

// OrderNativeWakeEffects canonicalizes the obligation set before persistence.
func OrderNativeWakeEffects(effects []assignment.EffectID) {
	slices.SortFunc(effects, func(a, b assignment.EffectID) int { return bytes.Compare(a[:], b[:]) })
}

// NativeWaitWithdrawal retains verified negative evidence on the confirmed
// turn that established one native subscription. The launch gate separates
// admission of the evidence from its effective withdrawal.
type NativeWaitWithdrawal struct {
	Read   ReadToken
	Reader string
	Direct bool
}

func validNativeWaitWithdrawal(wait ThreadEffect) bool {
	proof := wait.Native.Withdrawal
	if proof == (NativeWaitWithdrawal{}) {
		return true
	}
	n := wait.Native
	if wait.Effect.State != assignment.EffectConfirmed || !n.Waiting || !n.Interest.Valid() ||
		proof.Reader == "" || n.Coverage != (NativeThreadTarget{}) && n.Coverage.Reader != proof.Reader ||
		!validNativeWakeRead(proof.Read, n.Interest) {
		return false
	}
	scope := observation.ScanScope{Provider: observation.GitHub, Member: wait.Effect.Key.Thread.Member,
		Reader: proof.Reader, Repo: n.Interest.Repo, Subject: n.Interest, Endpoint: "detail"}
	return proof.Read.Scope == (ScanScope{Provider: string(scope.Provider), Identity: scope.Stream(), Repository: scope.Repo, Endpoint: scope.Endpoint})
}

func verifyNativeWithdrawal(wait ThreadEffect, load recordLookup, epoch uint64) error {
	read := wait.Native.Withdrawal.Read
	if read == (ReadToken{}) {
		return nil
	}
	if !wait.Native.RestartsWait && wait.Native.Previous != (assignment.EffectID{}) {
		value, err := load(ThreadEffectKey(wait.Native.Previous))
		if err != nil {
			return err
		}
		row, _ := value.(Row)
		prior, _ := row.Value.(ThreadEffect)
		if NativeTurnsShareWait(wait, prior) {
			return ErrConflict
		}
	}
	value, err := load(read.Scope.Key())
	if err != nil {
		return err
	}
	row, _ := value.(Row)
	cursor, ok := row.Value.(ScanCursor)
	if !ok || cursor.Scope != read.Scope || read.Epoch != epoch || cursor.Allocated < read.Sequence {
		return ErrConflict
	}
	return nil
}

// NativeWakeCancellation names a complete read proving no future start is
// applicable. An empty Observed target represents positive disqualification.
// A successor is needed when the read still matches the old discussion.
type NativeWakeCancellation struct {
	Read      ReadToken
	Observed  NativeThreadTarget
	Successor assignment.EffectID
}

func validNativeWakeRead(read ReadToken, subject assignment.Subject) bool {
	return read.Epoch > 0 && read.Sequence > 0 && read.Scope.valid() && read.Scope.Provider == "github" &&
		read.Scope.Endpoint == "detail" && read.Scope.Repository == subject.Repo
}

func validNativeWakeLifecycle(wake ThreadEffect) bool {
	n := wake.Native
	if n.Observation != (ReadToken{}) && (!n.Trigger.valid() || !validNativeWakeRead(n.Observation, n.Trigger.Subject)) {
		return false
	}
	cancel := n.Cancellation
	if cancel == (NativeWakeCancellation{}) {
		return true
	}
	if wake.Effect.State != assignment.EffectCancelled || !n.Trigger.valid() ||
		!validNativeWakeRead(cancel.Read, n.Trigger.Subject) ||
		n.Observation != (ReadToken{}) && (n.Observation.Epoch != cancel.Read.Epoch ||
			n.Observation.Scope != cancel.Read.Scope || n.Observation.Sequence >= cancel.Read.Sequence) ||
		wake.Effect.Proof != NativeWakeCancellationProof(wake) {
		return false
	}
	if cancel.Observed == (NativeThreadTarget{}) {
		return cancel.Successor == (assignment.EffectID{})
	}
	return cancel.Observed.valid() && cancel.Observed.Subject == n.Trigger.Subject && cancel.Observed.Reader == n.Trigger.Reader &&
		(cancel.Observed == n.Trigger) == (cancel.Successor != (assignment.EffectID{}))
}

func NativeWakeCancellationProof(wake ThreadEffect) assignment.Digest {
	evidence := wake.Native.Cancellation
	read, target := evidence.Read, evidence.Observed
	return digest("native-wake-cancelled-before-start", assignment.Digest(wake.Effect.Key.ID()), wake.Native.Nonce,
		read.Scope.Key().ID, read.Epoch, read.Sequence, target.Reader, target.Revision, target.Discussion, assignment.Digest(evidence.Successor))
}

func verifyNativeWakeSuccessor(wake ThreadEffect, load recordLookup, archived bool) error {
	id := wake.Native.Cancellation.Successor
	if id == (assignment.EffectID{}) {
		return nil
	}
	value, err := load(ThreadEffectKey(id))
	if err != nil {
		return err
	}
	row, _ := value.(Row)
	successor, ok := row.Value.(ThreadEffect)
	if !ok {
		return ErrConflict
	}
	if NativeTurnEndsWake(successor, wake) {
		return nil
	}
	// Preserve already stored cancellations from old archives. A cleared
	// same-target wait cannot prove a new cancellation or receipt outcome.
	if archived && nativeWakeSuccessor(successor, wake) && clearedNativeWakeInterest(successor, wake) {
		return nil
	}
	return ErrConflict
}

// NativeTurnEndsWake checks positive evidence that a successor ended or
// replaced the exact waiting context. A plain wait has no forge interest.
// Effective interest can also clear after a proved disqualification. A
// replacement of the confirmed execution binding ends the old wait.
func NativeTurnEndsWake(successor, wake ThreadEffect) bool {
	if !nativeWakeSuccessor(successor, wake) {
		return false
	}
	n := successor.Native
	return !n.Waiting || n.RestartsWait || !SameNativeResumeBinding(n, wake.Native) ||
		n.Interest != wake.Native.Trigger.Subject && !clearedNativeWakeInterest(successor, wake) ||
		n.Trigger == wake.Native.Trigger && n.Coverage == n.Trigger
}

func nativeWakeSuccessor(successor, wake ThreadEffect) bool {
	return successor.Native != nil && wake.Native != nil && successor.Effect.State == assignment.EffectConfirmed &&
		successor.Effect.Key.Thread == wake.Effect.Key.Thread && successor.Native.Order >= wake.Native.Order
}

func clearedNativeWakeInterest(successor, wake ThreadEffect) bool {
	n := successor.Native
	return n.Waiting && n.Interest == (assignment.Subject{}) &&
		successor.Effect.Proof == NativeThreadTerminalProof(n, "waiting", wake.Native.Trigger.Subject)
}

// NativeThreadTerminalProof includes the interest declared by the completed
// turn. Preserve the existing digest format so older turns remain readable.
func NativeThreadTerminalProof(attempt *NativeThreadAttempt, result string, interest assignment.Subject) assignment.Digest {
	fields := []string{"native-thread-terminal", fmt.Sprintf("%x", attempt.Nonce), attempt.Session, result, fmt.Sprint(interest)}
	data := []byte{1}
	for _, field := range fields {
		data = binary.BigEndian.AppendUint64(data, uint64(len(field)))
		data = append(data, field...)
	}
	return sha256.Sum256(data)
}

// SameNativeResumeBinding compares the immutable launcher binding. A
// session UUID alone cannot distinguish a fresh run from a resumed one.
func SameNativeResumeBinding(a, b *NativeThreadAttempt) bool {
	return a.Lineage == b.Lineage && a.Boot == b.Boot && a.Sandbox == b.Sandbox && a.Runtime == b.Runtime
}

// NativeTurnsShareWait verifies a confirmed turn in the same subscription.
// Reader-specific coverage and withdrawal are separate from its identity.
func NativeTurnsShareWait(successor, predecessor ThreadEffect) bool {
	a, b := successor.Native, predecessor.Native
	return a != nil && b != nil && successor.Effect.State == assignment.EffectConfirmed &&
		predecessor.Effect.State == assignment.EffectConfirmed &&
		successor.Effect.Key.Thread == predecessor.Effect.Key.Thread && a.Previous == predecessor.Effect.Key.ID() &&
		a.Order > b.Order && a.Waiting && b.Waiting && a.Interest.Valid() && a.Interest == b.Interest &&
		(a.Trigger == (NativeThreadTarget{}) || a.Trigger.Subject == a.Interest) &&
		a.Session == b.Session && SameNativeResumeBinding(a, b)
}
