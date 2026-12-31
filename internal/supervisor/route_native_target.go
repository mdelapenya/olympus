package supervisor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

var errNativeThreadTargetIneligible = errors.New("native thread target no longer qualifies")

type nativeThreadSnapshot struct {
	pull  Pull
	issue issue
}

func (s service) nativeThreadTarget(ctx context.Context, subject assignment.Subject, reader string, snapshot nativeThreadSnapshot) (reconstore.NativeThreadTarget, error) {
	var target reconstore.NativeThreadTarget
	if !subject.Valid() || reader == "" || s.secondary {
		return target, changed
	}
	var actor, head string
	switch subject.Kind {
	case assignment.PR:
		pull := snapshot.pull
		if uint64(pull.Number) != subject.Number || pull.Author == "" || !sha.MatchString(pull.Head) {
			return target, unavailable
		}
		if !pull.Open || pull.Author != s.Reviewer {
			return target, errNativeThreadTargetIneligible
		}
		actor, head = pull.Author, pull.Head
	case assignment.Issue:
		row := snapshot.issue
		if uint64(row.Number) != subject.Number || row.State != "open" && row.State != "closed" || row.User.Login == "" {
			return target, unavailable
		}
		if row.State != "open" || len(row.Pull) != 0 {
			return target, errNativeThreadTargetIneligible
		}
		if !exclusiveRoleOwner(row, s.Handle) && !hasReviewer(row.Body, s.Reviewer) {
			if row.Labels == nil {
				return target, unavailable
			}
			return target, errNativeThreadTargetIneligible
		}
		actor = row.User.Login
	default:
		return target, changed
	}
	paths := []string{s.issueURLPath(subject.Number) + "/comments"}
	if subject.Kind == assignment.PR {
		pull := fmt.Sprintf("%s/%d", s.pulls(), subject.Number)
		paths = append(paths, pull+"/reviews", pull+"/comments")
	}
	var entries []string
	for _, path := range paths {
		rows, err := pages[feedback](ctx, s, path)
		if err != nil {
			return target, err
		}
		seen := map[int64]bool{}
		for _, row := range rows {
			if row.ID <= 0 || seen[row.ID] {
				return target, unavailable
			}
			seen[row.ID] = true
			login := row.User.Login
			if login == "" {
				return target, unavailable
			}
			if login == s.Reviewer || login != actor && s.senderFor(login) == "" || row.State == "PENDING" {
				continue
			}
			entries = append(entries, fmt.Sprintf("%x", reconciliationDigest(path, fmt.Sprint(row.ID), login, row.URL,
				row.State, row.Commit, row.Created.UTC().String(), row.Submitted.UTC().String(), row.Updated.UTC().String(), row.Body)))
		}
	}
	slices.Sort(entries)
	return reconstore.NativeThreadTarget{Subject: subject, Reader: reader, Revision: head,
		Discussion: reconciliationDigest(append([]string{"native-thread-discussion", s.Repo, fmt.Sprint(subject)}, entries...)...)}, nil
}

func (rt *selectedRuntime) readNativeThreadTarget(ctx context.Context, p Policy, subject assignment.Subject, reader string) (reconstore.NativeThreadTarget, reconstore.ReadToken, error) {
	s, primary, err := rt.currentRepository(p.Handle, p.Repo)
	if err != nil {
		return reconstore.NativeThreadTarget{}, reconstore.ReadToken{}, err
	}
	if primary != p || rt.config.Repositories[p.Repo] != subject.Repo || reader == "" || rt.owner.repositoryReader(s) != reader {
		return reconstore.NativeThreadTarget{}, reconstore.ReadToken{}, changed
	}
	pin, err := rt.owner.verifyRepository(ctx, s)
	if err != nil {
		return reconstore.NativeThreadTarget{}, reconstore.ReadToken{}, err
	}
	if pin.reader != reader {
		return reconstore.NativeThreadTarget{}, reconstore.ReadToken{}, changed
	}
	_, token, err := rt.owner.allocateDetailRead(ctx, rt.owner.member(p.Handle), pin, subject)
	if err != nil {
		return reconstore.NativeThreadTarget{}, reconstore.ReadToken{}, err
	}
	var snapshot nativeThreadSnapshot
	if subject.Kind == assignment.PR {
		live := newSnapshot()
		_, err = s.pullFact(ctx, int(subject.Number), live)
		snapshot.pull = live.Pulls[int(subject.Number)]
	} else {
		err = s.api(ctx, s.github, s.issueURLPath(subject.Number), nil, &snapshot.issue)
	}
	if err != nil {
		return reconstore.NativeThreadTarget{}, reconstore.ReadToken{}, err
	}
	target, err := s.nativeThreadTarget(ctx, subject, reader, snapshot)
	return target, token, err
}

func newestNativeThreads(state reconstore.State, member assignment.MemberKey) map[assignment.ThreadKey]reconstore.ThreadEffect {
	latest := map[assignment.ThreadKey]reconstore.ThreadEffect{}
	for _, record := range state.Records {
		effect, ok := record.Value.(reconstore.ThreadEffect)
		if !ok || effect.Native == nil || effect.Effect.State != assignment.EffectConfirmed || effect.Effect.Key.Thread.Member != member {
			continue
		}
		thread := effect.Effect.Key.Thread
		before := latest[thread]
		if before.Native == nil || effect.Native.Order > before.Native.Order ||
			effect.Native.Order == before.Native.Order &&
				slackTime(effect.Effect.Authority.Recipient.Source.Slack.MessageTS).After(slackTime(before.Effect.Authority.Recipient.Source.Slack.MessageTS)) {
			latest[thread] = effect
		}
	}
	return latest
}

func nativeThreadWake(parent reconstore.ThreadEffect, next reconstore.NativeThreadTarget, token reconstore.ReadToken) reconstore.ThreadEffect {
	binding := *parent.Native
	thread := parent.Effect.Key.Thread
	kind := assignment.ForgeIssue
	if next.Subject.Kind == assignment.PR {
		kind = assignment.ForgePR
	}
	subject := assignment.ForgeKey{Repo: next.Subject.Repo, Kind: kind, ID: next.Subject.Number}
	ref := assignment.EventRef{
		Recipient: assignment.RecipientKey{Member: thread.Member, Source: assignment.SourceKey{Forge: subject}},
		Revision: reconciliationDigest("native-thread-wake-observation", fmt.Sprintf("%x", parent.Effect.Key.ID()), next.Reader,
			next.Revision, fmt.Sprintf("%x", next.Discussion), fmt.Sprint(token.Epoch), fmt.Sprint(token.Sequence)),
	}
	k := assignment.EffectKey{Thread: thread, Action: reconstore.NativeThreadAction, Events: []assignment.EventRef{parent.Effect.Authority, ref},
		Destination: assignment.Destination{Member: thread.Member, Provider: "slack", Target: thread.Root}}
	return reconstore.ThreadEffect{Effect: assignment.Effect{State: assignment.EffectPending, Authority: parent.Effect.Authority,
		EffectIntent: assignment.EffectIntent{Key: k, Payload: ref.Revision}},
		Native: &reconstore.NativeThreadAttempt{Sandbox: binding.Sandbox, Boot: binding.Boot, Runtime: binding.Runtime, Lineage: binding.Lineage,
			Order: binding.Order + 1, Previous: parent.Effect.Key.ID(), Trigger: next, Observation: token}}
}

func nativeThreadWakeMatches(state reconstore.State, latest, wake reconstore.ThreadEffect) bool {
	existing := nativeThreadObservedWake(state, latest, wake.Native.Trigger)
	return existing.Native != nil && existing.Key() == wake.Key()
}

// Resolve an exact discussion against the current wait and any Slack
// successors that preserved that wait. The retained baseline fixes the
// reader scope even when a successor has provisional or wrong-reader data.
func nativeThreadObservedWake(state reconstore.State, latest reconstore.ThreadEffect, target reconstore.NativeThreadTarget) reconstore.ThreadEffect {
	if latest.Native == nil || !latest.Native.Waiting || nativeWaitWithdrawn(state, latest) ||
		latest.Native.Order == ^uint64(0) || nativeWaitWithdrawal(state, latest) != (reconstore.NativeWaitWithdrawal{}) {
		return reconstore.ThreadEffect{}
	}
	coverage, _ := nativeWaitCoverage(state, latest)
	if coverage.Subject != target.Subject || coverage.Reader != target.Reader || coverage.Discussion == target.Discussion {
		return reconstore.ThreadEffect{}
	}
	byParent := map[assignment.EffectID]reconstore.ThreadEffect{}
	for _, row := range state.Records {
		effect, ok := row.Value.(reconstore.ThreadEffect)
		if !ok || effect.Native == nil || effect.Effect.Key.Thread != latest.Effect.Key.Thread ||
			effect.Native.Trigger != target || effect.Native.Cancellation != (reconstore.NativeWakeCancellation{}) {
			continue
		}
		parent := effect.Native.Previous
		previous := byParent[parent]
		if previous.Native == nil || effect.Native.Observation.Sequence > previous.Native.Observation.Sequence {
			byParent[parent] = effect
		}
	}
	for latest.Native != nil {
		if mostRecent, ok := byParent[latest.Effect.Key.ID()]; ok {
			return mostRecent
		}
		latest = inheritedNativeWait(state, latest)
	}
	return reconstore.ThreadEffect{}
}

func nativeWaitPredecessor(state reconstore.State, latest reconstore.ThreadEffect) reconstore.ThreadEffect {
	if latest.Native.RestartsWait {
		return reconstore.ThreadEffect{}
	}
	prior, ok := state.Records[reconstore.ThreadEffectKey(latest.Native.Previous)].Value.(reconstore.ThreadEffect)
	if !ok || !reconstore.NativeTurnsShareWait(latest, prior) {
		return reconstore.ThreadEffect{}
	}
	return prior
}

func inheritedNativeWait(state reconstore.State, latest reconstore.ThreadEffect) reconstore.ThreadEffect {
	if latest.Native.Trigger != (reconstore.NativeThreadTarget{}) {
		return reconstore.ThreadEffect{}
	}
	prior := nativeWaitPredecessor(state, latest)
	if prior.Native != nil && prior.Native.Withdrawn {
		return reconstore.ThreadEffect{}
	}
	return prior
}

// Older settlements could leave a compatible successor live after its
// predecessor was withdrawn. Only a later authorized turn can start again.
func nativeWaitGeneration(state reconstore.State, wait reconstore.ThreadEffect) assignment.EffectID {
	var generation assignment.EffectID
	for wait.Native != nil {
		generation = wait.Effect.Key.ID()
		wait = nativeWaitPredecessor(state, wait)
	}
	return generation
}

func nativeWaitWithdrawn(state reconstore.State, wait reconstore.ThreadEffect) bool {
	for wait.Native != nil {
		if wait.Native.Withdrawn {
			return true
		}
		wait = nativeWaitPredecessor(state, wait)
	}
	return false
}

// Prefer the first verified baseline in the compatible chain. Older writers
// could leave later Slack turns provisional or grant them a different reader's
// baseline. Neither observation transfers the original wait to a new scope.
func nativeWaitCoverage(state reconstore.State, wait reconstore.ThreadEffect) (reconstore.NativeThreadTarget, bool) {
	var coverage reconstore.NativeThreadTarget
	var forgeApplied bool
	for wait.Native != nil {
		if current := wait.Native.Coverage; current != (reconstore.NativeThreadTarget{}) {
			coverage, forgeApplied = current, wait.Native.Trigger == current
		}
		wait = inheritedNativeWait(state, wait)
	}
	return coverage, forgeApplied
}

func mergeNativeThreadDisposition(current, next assignment.EventState) assignment.EventState {
	// One unresolved obligation keeps the object pending even when another
	// thread has a positive terminal result.
	switch {
	case current == assignment.EventPending || next == assignment.EventPending:
		return assignment.EventPending
	case current == assignment.EventQueued || next == assignment.EventQueued:
		return assignment.EventQueued
	case current == assignment.EventRejected || next == assignment.EventRejected:
		return assignment.EventRejected
	default:
		return assignment.EventDelivered
	}
}

type nativeDetailCapture struct {
	generations map[assignment.EffectID]bool
	pending     map[assignment.EffectID]bool
}

// Capture before fetching detail so deferred evidence can only follow
// successors within a subscription that existed when the read started.
func (r *reconciliationOwner) captureNativeDetail(ctx context.Context, s service, subject assignment.Subject) (nativeDetailCapture, error) {
	var capture nativeDetailCapture
	if s.secondary || r.repositoryReader == nil {
		return capture, nil
	}
	member := r.member(s.Handle)
	state, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member}})
	if err != nil {
		return capture, err
	}
	capture.generations = make(map[assignment.EffectID]bool)
	for thread, wait := range newestNativeThreads(state, member) {
		if wait.Native.Waiting && wait.Native.Interest == subject && !nativeWaitWithdrawn(state, wait) && !threadBoundToIssue(state, thread) {
			capture.generations[nativeWaitGeneration(state, wait)] = true
		}
	}
	capture.pending = make(map[assignment.EffectID]bool)
	for _, row := range state.Records {
		if wake, ok := row.Value.(reconstore.ThreadEffect); ok && wake.Native != nil &&
			wake.Effect.Key.Thread.Member == member && wake.Effect.State == assignment.EffectPending &&
			wake.Native.Trigger.Subject == subject {
			capture.pending[wake.Effect.Key.ID()] = true
		}
	}
	return capture, nil
}

// Scheduled and targeted observations use the same read fence. Bind only the
// exact recipients captured for this read, in the same commit as any new wake.
func (r *reconciliationOwner) reconcileNativeThreadTargets(ctx context.Context, s service, subject assignment.Subject, token reconstore.ReadToken,
	snapshot nativeThreadSnapshot, candidates []reconstore.Recipient, capture nativeDetailCapture) (nativeWakeResults, error) {
	read := sync.OnceValues(func() (reconstore.NativeThreadTarget, error) {
		return s.nativeThreadTarget(ctx, subject, r.repositoryReader(s), snapshot)
	})
	var previousConflict error
	for attempt := 0; ; attempt++ {
		results, err := r.applyNativeThreadTargets(ctx, s, subject, token, read, candidates, capture, previousConflict)
		if !errors.Is(err, errNativeObservationConflict) || attempt == 2 || ctx.Err() != nil {
			return results, err
		}
		previousConflict = err
	}
}

var errNativeObservationConflict = errors.New("native wait changed during observation")

func (r *reconciliationOwner) applyNativeThreadTargets(ctx context.Context, s service, subject assignment.Subject, token reconstore.ReadToken,
	read func() (reconstore.NativeThreadTarget, error), candidates []reconstore.Recipient, capture nativeDetailCapture, previousConflict error,
) (nativeWakeResults, error) {
	if s.secondary || r.repositoryReader == nil {
		return nil, nil
	}
	member := r.member(s.Handle)
	reader := r.repositoryReader(s)
	if reader == "" || token.Scope != reconciliationScope(detailScope(member, reconciliationRepo{key: subject.Repo, reader: reader}, subject)) {
		return nil, changed
	}
	state, versions, err := r.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member}})
	if err != nil {
		return nil, err
	}
	var waiting []reconstore.ThreadEffect
	var inScope, outsideCapture bool
	latest := newestNativeThreads(state, member)
	for thread, effect := range latest {
		if effect.Native.Interest == subject && effect.Native.Waiting && !threadBoundToIssue(state, thread) {
			if !nativeWaitWithdrawn(state, effect) {
				if capture.generations[nativeWaitGeneration(state, effect)] {
					waiting = append(waiting, effect)
				} else {
					outsideCapture = true
				}
			}
			inScope = true
		}
	}
	results := make(nativeWakeResults)
	var unbound []reconstore.Recipient
	var bound []reconstore.NativeWake
	for _, candidate := range candidates {
		current, ok := state.Records[candidate.Key()].Value.(reconstore.Recipient)
		if !ok || terminalRelayRecipient(current) {
			continue
		}
		binding := reconstore.NativeWake{Delivery: current.Delivery, Member: current.Member}
		if prior, ok := state.Records[binding.Key()].Value.(reconstore.NativeWake); ok {
			results[current.Key()] = nativeWakeResult{state: assignment.EventPending, exact: true}
			if prior.Target.Reader == reader && prior.Read.Scope == token.Scope && prior.Read.Epoch == token.Epoch {
				bound = append(bound, prior)
			}
		} else if current.Reason == legacyNativeWakeReason {
			// Old journals cannot prove which wake, if any, they covered.
			results[current.Key()] = nativeWakeResult{state: assignment.EventPending}
		} else {
			unbound = append(unbound, current)
		}
	}
	// An old outcome keeps the native route identifiable, without proving
	// anything about a newly arrived generation.
	if !inScope {
		for _, row := range state.Records {
			if effect, ok := row.Value.(reconstore.ThreadEffect); ok && effect.Native != nil &&
				effect.Effect.Key.Thread.Member == member && effect.Native.Trigger.Subject == subject {
				inScope = true
				break
			}
		}
	}
	if outsideCapture {
		for _, rec := range unbound {
			results[rec.Key()] = nativeWakeResult{state: assignment.EventPending, exact: true}
		}
	}
	if previousConflict != nil && len(waiting) == 0 {
		return nil, previousConflict
	}
	if !inScope && len(results) == 0 {
		return nil, nil
	}
	if len(waiting) == 0 && len(bound) == 0 {
		var pending bool
		for _, row := range state.Records {
			if wake, ok := row.Value.(reconstore.ThreadEffect); ok && wake.Native != nil &&
				wake.Effect.Key.Thread.Member == member && wake.Effect.State == assignment.EffectPending &&
				wake.Native.Trigger.Subject == subject && wake.Native.Trigger.Reader == reader && capture.pending[wake.Effect.Key.ID()] {
				pending = true
				break
			}
		}
		if !pending {
			return results, nil
		}
	}

	target, err := read()
	if errors.Is(err, errNativeThreadTargetIneligible) {
		return r.reconcileNativeWithdrawal(ctx, state, member, subject, token, reader, capture, waiting, candidates, results)
	}
	if err != nil {
		if len(waiting) != 0 {
			for _, rec := range unbound {
				results[rec.Key()] = nativeWakeResult{state: assignment.EventPending}
			}
		}
		return results, err
	}
	delta := reconstore.Delta{Reads: []reconstore.ReadToken{token}}
	expected := reconstore.VersionSet{Epoch: versions.Epoch, Records: map[reconstore.RecordKey]assignment.Version{}}
	add := func(record reconstore.Record) {
		recordKey := record.Key()
		version := versions.Records[recordKey]
		expected.Records[recordKey] = version
		row := reconstore.Row{Value: record, Version: version + 1}
		delta.Records = append(delta.Records, row)
		state.Records[recordKey] = row
	}
	retireObsoleteNativeWakes(state, latest, member, subject, reader, token, target, capture.pending, add)
	var observed []assignment.EffectID
	var proposed []nativeWakeProposal
	uncertain := outsideCapture
	var covered bool
	for _, wait := range waiting {
		exact, held, unchanged, err := observeNativeWait(state, wait, target, reader, token, add, &proposed)
		if err != nil {
			return nil, err
		}
		uncertain = uncertain || held
		covered = covered || unchanged
		if exact != (assignment.EffectID{}) {
			observed = append(observed, exact)
		}
	}
	// A covered recipient needs a complete obligation set. Do not release
	// new effects from this read while its exact association is unresolved.
	if !uncertain || len(unbound) == 0 {
		for _, next := range proposed {
			expected.Records[next.wait] = versions.Records[next.wait]
			add(next.effect)
		}
	}
	reconstore.OrderNativeWakeEffects(observed)
	for _, rec := range unbound {
		switch {
		case len(waiting) == 0:
			// A historical turn alone cannot prove application of this hint.
		case uncertain:
			results[rec.Key()] = nativeWakeResult{state: assignment.EventPending, exact: outsideCapture}
		case len(observed) == 0:
			if covered {
				results[rec.Key()] = nativeWakeResult{state: assignment.EventDelivered}
			}
		default:
			binding := reconstore.NativeWake{Delivery: rec.Delivery, Member: member, Target: target, Read: token, Effects: observed}
			expected.Records[rec.Key()] = versions.Records[rec.Key()]
			add(binding)
			bound = append(bound, binding)
		}
	}
	for _, binding := range bound {
		rec := reconstore.Recipient{Delivery: binding.Delivery, Member: binding.Member}
		results[rec.Key()] = nativeWakeApplication(state, binding)
	}
	if len(delta.Records) == 0 {
		return results, nil
	}
	id := reconciliationDigest("native-thread-observation", token.Scope.Identity, token.Scope.Endpoint, token.Scope.Filters,
		fmt.Sprint(subject), fmt.Sprint(token.Sequence))
	if err := r.write(ctx, id, reconstore.Expect{VersionSet: expected}, delta); err != nil {
		if errors.Is(err, reconstore.ErrConflict) {
			return nil, errors.Join(errNativeObservationConflict, err)
		}
		return nil, err
	}
	return results, nil
}

func mergeNativeThreadWake(state assignment.EventState, reason string, native nativeWakeResult, noAssignment bool) (assignment.EventState, string) {
	if native.state == assignment.EventPending || native.state == assignment.EventQueued {
		return native.state, "native-thread-application-pending"
	}
	if native.exact || noAssignment {
		if native.state == assignment.EventDelivered {
			return native.state, ""
		}
		if native.state == assignment.EventRejected {
			return native.state, "native-thread-discussion-rejected"
		}
	}
	return state, reason
}

func (rt *selectedRuntime) executeNativeThreadWakes(ctx context.Context, f *subscription, state reconstore.State) error {
	member := rt.owner.member(f.policy.Handle)
	var pending []reconstore.ThreadEffect
	for _, record := range state.Records {
		effect, ok := record.Value.(reconstore.ThreadEffect)
		if ok && effect.Native != nil && effect.Native.Trigger != (reconstore.NativeThreadTarget{}) &&
			effect.Effect.State == assignment.EffectPending && effect.Effect.Key.Thread.Member == member {
			pending = append(pending, effect)
		}
	}
	slices.SortFunc(pending, func(a, b reconstore.ThreadEffect) int {
		x, y := a.Key().ID, b.Key().ID
		return slices.Compare(x[:], y[:])
	})
	var problems error
	for _, wake := range pending {
		executed, err := rt.executeNativeThreadTurn(ctx, f, nil, wake.Effect.Authority, wake.Effect.Key.Thread, wake)
		if executed {
			return errors.Join(problems, err)
		}
		problems = errors.Join(problems, err)
	}
	return problems
}
