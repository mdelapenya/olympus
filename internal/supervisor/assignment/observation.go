package assignment

import (
	"math"
	"slices"
)

type ObservationKey struct {
	Stream   string
	Sequence uint64
}

type Membership string

const (
	Present Membership = "present"
	Removed Membership = "removed"
	Closed  Membership = "closed"
)

// Observation contains only a validated per-object fact. Partial or missing
// reads and inventory omissions belong in scan state. Order values are only
// comparable within a verified OrderDomain. A direct, verified reconciliation
// may explicitly supersede contradictory facts from other domains.
type Observation struct {
	Scope       FenceKey
	Key         ObservationKey
	OrderDomain string
	Order       uint64
	Status      Membership
	Proof       Digest
	Reconciles  []ObservationKey
}

func (Observation) assignmentInput() {}

type Fence struct {
	Key          FenceKey
	Version      Version
	Epoch        uint64
	Observations map[ObservationKey]Observation
	Barriers     map[ObservationKey]Barrier
}

type Barrier struct {
	Epoch  uint64
	Cutoff Cutoff
}

// Cutoff closes one durable barrier using verifier-supplied same-workspace
// evidence acquired after that barrier was committed.
type Cutoff struct {
	Scope     FenceKey
	Barrier   ObservationKey
	Epoch     uint64
	Workspace string
	Upper     SlackStamp
	Issuer    string
	Proof     Digest
}

func (Cutoff) assignmentInput() {}

func (r reduction) cutoff(input Cutoff) error {
	parsed, err := ParseSlackStamp(input.Upper.Raw)
	if !input.Scope.Valid() || input.Workspace == "" || input.Issuer == "" ||
		input.Proof == (Digest{}) || err != nil || parsed != input.Upper {
		return ErrInvalid
	}
	fence := r.fence(input.Scope)
	barrier, ok := fence.Barriers[input.Barrier]
	if !ok || input.Epoch != barrier.Epoch {
		return ErrStale
	}
	if barrier.Cutoff == input {
		return nil
	}
	if barrier.Cutoff != (Cutoff{}) {
		return ErrConflict
	}
	barrier.Cutoff = input
	fence.Barriers[input.Barrier] = barrier
	return r.writeFence(fence)
}

func (r reduction) observe(input Observation) error {
	if !input.Scope.Valid() || input.Key.Stream == "" || input.Key.Sequence == 0 ||
		input.OrderDomain == "" || input.Order == 0 || input.Proof == (Digest{}) {
		return ErrInvalid
	}
	switch input.Status {
	case Present, Removed, Closed:
	default:
		return ErrInvalid
	}
	fence := r.fence(input.Scope)
	if old, ok := fence.Observations[input.Key]; ok {
		if sameObservation(old, input) {
			return nil
		}
		return ErrConflict
	}
	for _, previous := range input.Reconciles {
		old, ok := fence.Observations[previous]
		if !ok || old.OrderDomain == input.OrderDomain {
			return ErrInvalid
		}
	}
	input.Reconciles = slices.Clone(input.Reconciles)
	fence.Observations[input.Key] = input
	before := fence.Epoch
	if err := fence.recordEpisodes(input.OrderDomain); err != nil {
		return err
	}
	if err := r.writeFence(fence); err != nil {
		return err
	}
	if fence.Epoch != before {
		return r.retire(input.Scope)
	}
	return nil
}

func sameObservation(a, b Observation) bool {
	return a.Scope == b.Scope && a.Key == b.Key && a.OrderDomain == b.OrderDomain &&
		a.Order == b.Order && a.Status == b.Status && a.Proof == b.Proof &&
		slices.Equal(a.Reconciles, b.Reconciles)
}

// An out-of-order negative still fences its episode. A late intervening positive
// can reveal a distinct episode between negatives that were already stored.
func (fence *Fence) recordEpisodes(domain string) error {
	var facts []Observation
	for _, fact := range fence.Observations {
		if fact.OrderDomain == domain {
			facts = append(facts, fact)
		}
	}
	slices.SortFunc(facts, compareObservation)
	var candidate ObservationKey
	var fenced bool
	var order uint64
	commit := func() error {
		if fenced || candidate == (ObservationKey{}) {
			return nil
		}
		if fence.Epoch == math.MaxUint64 {
			return ErrExhausted
		}
		fence.Epoch++
		fence.Barriers[candidate] = Barrier{Epoch: fence.Epoch}
		return nil
	}
	for _, fact := range facts {
		if fact.Status == Present {
			// A tied positive and negative do not establish an intervening
			// reassignment. Membership remains held while the conflict exists.
			if fact.Order == order {
				continue
			}
			if err := commit(); err != nil {
				return err
			}
			candidate, fenced = ObservationKey{}, false
			continue
		}
		if candidate == (ObservationKey{}) {
			candidate = fact.Key
		}
		_, hasBarrier := fence.Barriers[fact.Key]
		fenced = fenced || hasBarrier
		order = fact.Order
	}
	return commit()
}

func compareObservation(a, b Observation) int {
	switch {
	case a.Order < b.Order:
		return -1
	case a.Order > b.Order:
		return 1
	case a.Status == Present && b.Status != Present:
		return 1
	case a.Status != Present && b.Status == Present:
		return -1
	case a.Key.Stream < b.Key.Stream:
		return -1
	case a.Key.Stream > b.Key.Stream:
		return 1
	case a.Key.Sequence < b.Key.Sequence:
		return -1
	case a.Key.Sequence > b.Key.Sequence:
		return 1
	}
	return 0
}

func (fence Fence) permitsCurrent() bool {
	reconciled := map[string]uint64{}
	for _, fact := range fence.Observations {
		for _, prior := range fact.Reconciles {
			old := fence.Observations[prior]
			if old.Order > reconciled[old.OrderDomain] {
				reconciled[old.OrderDomain] = old.Order
			}
		}
	}
	latest := map[string]uint64{}
	for _, fact := range fence.Observations {
		if fact.Order > reconciled[fact.OrderDomain] && fact.Order > latest[fact.OrderDomain] {
			latest[fact.OrderDomain] = fact.Order
		}
	}
	for _, fact := range fence.Observations {
		if fact.Order <= reconciled[fact.OrderDomain] || fact.Order != latest[fact.OrderDomain] {
			continue
		}
		if fact.Status != Present {
			return false
		}
	}
	for _, barrier := range fence.Barriers {
		if barrier.Cutoff == (Cutoff{}) {
			return false
		}
	}
	return true
}

func (fence Fence) fresh(slack SlackKey) (comparable, fresh bool) {
	for _, barrier := range fence.Barriers {
		if barrier.Cutoff.Workspace != slack.Workspace {
			return false, false
		}
	}
	stamp, err := ParseSlackStamp(slack.MessageTS)
	if err != nil {
		return false, false
	}
	for _, barrier := range fence.Barriers {
		if stamp.Compare(barrier.Cutoff.Upper) <= 0 {
			return true, false
		}
	}
	return true, true
}

func (r reduction) retire(scope FenceKey) error {
	for _, phase := range []Phase{Plan, Implementation} {
		key := AssignmentKey{scope.Member, scope.Role, phase, scope.Target}
		if !key.Valid() {
			continue
		}
		row := r.assignment(key)
		if !row.active() {
			continue
		}
		row.Retired = true
		row.Subscription = false
		row.cancelUnstarted("retired", EventRejected)
		if err := r.invalidateChild(row, "plan-retired"); err != nil {
			return err
		}
		if err := r.writeAssignment(row); err != nil {
			return err
		}
	}
	return nil
}

// LegacyRetirementDomain identifies exact negative facts imported from legacy
// retirement records. Their source clocks cannot be compared to provider reads.
const LegacyRetirementDomain = "legacy-retirement"

// LegacyRetirementsFor returns the imported barrier that a fresh, verified
// Slack request and current exact positive PR read can reconcile. The scope
// and cutoff remain in the fence and continue to constrain future admissions.
func (fence Fence) LegacyRetirementsFor(source SlackKey) []ObservationKey {
	if !source.Valid() || fence.Key.Role != Reviewer || fence.Key.Target.Kind != PR {
		return nil
	}
	comparable, fresh := fence.fresh(source)
	if !comparable || !fresh {
		return nil
	}
	var imported ObservationKey
	for id, barrier := range fence.Barriers {
		fact := fence.Observations[id]
		if id.Stream != LegacyRetirementDomain || fact.OrderDomain != LegacyRetirementDomain ||
			fact.Scope != fence.Key || fact.Status != Removed || fact.Order != id.Sequence ||
			barrier.Cutoff.Barrier != id || barrier.Cutoff.Epoch != barrier.Epoch || barrier.Cutoff.Scope != fence.Key {
			continue
		}
		if imported != (ObservationKey{}) {
			return nil
		}
		imported = id
	}
	if imported == (ObservationKey{}) {
		return nil
	}
	return []ObservationKey{imported}
}
