package supervisor

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/observation"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
	"github.com/mdelapenya/olympus/internal/wake"
)

// A selected writer owns reconciliation and effects for this member. Pins
// come from the selected enrollment, independently of relay observations.
type reconciliationOwner struct {
	memberDirectory  func(assignment.MemberKey) string
	repositoryReader func(service) string
	verifyTurn       selectedTurnVerifier
	writer           reconstore.Writer
	detailRecovery   *detailReadRecovery
	installation     string
	epoch            uint64
	clockProfiles    map[string]reconpolicy.ClockProfile
	repositories     map[string]reconciliationRepo
	planProof        func(context.Context, service, issue, reconstore.ReadToken) (assignment.PlanApproval, error)
	reviewProof      func(context.Context, service, assignment.EventRef, Pull) (reviewProof, error)
}

type reconciliationRepo struct {
	key    assignment.RepoKey
	reader string
}

type reviewProof struct {
	member  reconpolicy.MemberPolicy
	grant   reconpolicy.RepoGrant
	request reconpolicy.Request
	facts   reconpolicy.Evidence
}

func reconciliationDigest(fields ...string) assignment.Digest {
	data := []byte{1}
	for _, field := range fields {
		data = binary.BigEndian.AppendUint64(data, uint64(len(field)))
		data = append(data, field...)
	}
	return sha256.Sum256(data)
}

func (r *reconciliationOwner) member(handle string) assignment.MemberKey {
	return assignment.MemberKey{Installation: r.installation, Member: handle}
}

func (r *reconciliationOwner) relayRecipient(w githubWork) reconstore.Recipient {
	return reconstore.Recipient{
		Delivery: reconstore.DeliveryKey{Relay: reconstore.RelayKey{
			Epoch: w.Epoch, Observer: w.Item.Observer, ObserverInstallation: uint64(w.Item.InstallationID),
			Subject: assignment.Subject{
				Repo: assignment.RepoKey{Host: "github.com", ID: uint64(w.Item.RepositoryID)},
				Kind: assignment.SubjectKind(w.Item.Kind), Number: uint64(w.Item.Number),
			}, Generation: uint64(w.Item.Generation),
		}},
		Member: r.member(w.Member), State: assignment.EventPending, Reason: "pending-object-observation",
	}
}

func (r *reconciliationOwner) relayFanout(ctx context.Context, b wake.Batch, routes func(wake.Key) (githubRoute, bool)) (map[wake.Item][]string, error) {
	addressed := make(map[wake.Item][]string, len(b.Items))
	for _, item := range b.Items {
		route, ok := routes(item.Key)
		if !ok {
			return nil, reconstore.ErrInvalid
		}
		var recipients []reconstore.Recipient
		for _, handle := range route.Members {
			recipients = append(recipients, r.relayRecipient(githubWork{Epoch: b.Epoch, Item: item, Member: handle}))
		}
		delivery, err := r.writeRelayRecipients(ctx, recipients)
		if err != nil {
			return nil, err
		}
		for _, member := range delivery.Recipients {
			if slices.Contains(route.Members, member.Member) {
				addressed[item] = append(addressed[item], member.Member)
			}
		}
	}
	return addressed, nil
}

// Restore only the recorded member for each authorized compatibility
// entry. The current route cannot add recipients to a historical event.
func (r *reconciliationOwner) restoreRelayRecipients(ctx context.Context, h *githubInbox) error {
	batches := map[reconstore.DeliveryKey][]reconstore.Recipient{}
	var order []reconstore.DeliveryKey
	ids := make([]string, 0, len(h.state.Pending))
	for id := range h.state.Pending {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		work := h.state.Pending[id]
		if !h.authorized(work) {
			continue
		}
		recipient := r.relayRecipient(work)
		if len(batches[recipient.Delivery]) == 0 {
			order = append(order, recipient.Delivery)
		}
		batches[recipient.Delivery] = append(batches[recipient.Delivery], recipient)
	}
	for _, delivery := range order {
		recipients := batches[delivery]
		if _, err := r.writeRelayRecipients(ctx, recipients); err != nil {
			return err
		}
		var keys []reconstore.RecordKey
		for _, recipient := range recipients {
			keys = append(keys, recipient.Key())
		}
		state, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Records: keys})
		if err != nil {
			return err
		}
		for _, recipient := range recipients {
			existing, ok := state.Records[recipient.Key()].Value.(reconstore.Recipient)
			if !ok || existing.Member != recipient.Member || existing.Delivery != recipient.Delivery {
				return reconstore.ErrConflict
			}
		}
	}
	return nil
}

func (r *reconciliationOwner) writeRelayRecipients(ctx context.Context, recipients []reconstore.Recipient) (reconstore.Delivery, error) {
	if len(recipients) == 0 {
		return reconstore.Delivery{}, reconstore.ErrInvalid
	}
	delivery := reconstore.Delivery{Delivery: recipients[0].Delivery}
	for _, recipient := range recipients {
		delivery.Recipients = append(delivery.Recipients, recipient.Member)
	}
	k := delivery.Delivery.Relay
	delivery.Proof = reconciliationDigest("relay", k.Epoch, k.Observer, strconv.FormatUint(k.ObserverInstallation, 10),
		k.Subject.Repo.Host, strconv.FormatUint(k.Subject.Repo.ID, 10), string(k.Subject.Kind),
		strconv.FormatUint(k.Subject.Number, 10), strconv.FormatUint(k.Generation, 10))
	id := reconstore.ChangeID(delivery.Proof)
	receipt, exists, err := r.writer.Receipt(ctx, id)
	if err != nil {
		return reconstore.Delivery{}, err
	}
	if exists {
		if receipt.Epoch != r.epoch || receipt.ID != id {
			return reconstore.Delivery{}, reconstore.ErrConflict
		}
		// Replays, including a replay after a compatibility import, address
		// exactly the immutable recipient set from the first commit.
		state, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{delivery.Key()}})
		if err != nil {
			return reconstore.Delivery{}, err
		}
		existing, ok := state.Records[delivery.Key()].Value.(reconstore.Delivery)
		if !ok || existing.Delivery != delivery.Delivery {
			return reconstore.Delivery{}, reconstore.ErrConflict
		}
		return existing, nil
	}
	_, err = r.writer.ObserveAndFanout(ctx, id, r.epoch, reconstore.Fanout{Delivery: delivery, Recipients: recipients})
	return delivery, r.committed(ctx, id, err)
}

func (r *reconciliationOwner) committed(ctx context.Context, id reconstore.ChangeID, err error) error {
	if !errors.Is(err, reconstore.ErrUnknownCommit) {
		return err
	}
	receipt, ok, readErr := r.writer.Receipt(ctx, id)
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	if ok && receipt.ID == id && receipt.Epoch == r.epoch {
		return nil
	}
	return err
}

func (r *reconciliationOwner) write(ctx context.Context, id assignment.Digest, expect reconstore.Expect, delta reconstore.Delta) error {
	change := reconstore.ChangeID(id)
	_, err := r.writer.Apply(ctx, change, expect, delta)
	return r.committed(ctx, change, err)
}

func (r *reconciliationOwner) update(ctx context.Context, scope reconstore.Scope, input assignment.Input, read reconstore.ReadToken) error {
	if member := launchMutationMember(input); r.memberDirectory != nil && member != (assignment.MemberKey{}) {
		dir := r.memberDirectory(member)
		if dir == "" {
			return badHandoff
		}
		bounded, cancel := context.WithTimeout(ctx, launchWindow)
		defer cancel()
		ctx = bounded
		gate, err := authorizationGate(ctx, dir)
		if err != nil {
			return err
		}
		defer gate.Close()
	}
	state, versions, err := r.writer.Snapshot(ctx, scope)
	if err != nil {
		return err
	}
	if plan, ok := input.(assignment.PlanApproval); ok {
		if pendingFenceInhibition(state, plan.Parent.Assignment.Fence()) ||
			plan.Implementation != nil && pendingFenceInhibition(state, plan.Implementation.Authority.Assignment.Fence()) {
			return assignment.ErrHeld
		}
	}
	delta, err := assignment.Reduce(state.State, input)
	if err != nil || len(delta.Assignments)+len(delta.Fences) == 0 {
		return err
	}
	projection, err := r.projectRecipients(ctx, state, &versions, delta)
	if err != nil {
		return err
	}
	change := reconstore.Delta{Delta: delta, Records: append(projection, subscriptionRecords(state, &versions, delta)...)}
	if read.Sequence != 0 {
		change.Reads = []reconstore.ReadToken{read}
	}
	if plan, ok := input.(assignment.PlanApproval); ok && plan.Implementation != nil && plan.ChildReadOrder != 0 {
		change.Reads = append(change.Reads, reconstore.ReadToken{Scope: linkedChildReadScope(plan.Implementation.Authority.Assignment),
			Epoch: r.epoch, Sequence: plan.ChildReadOrder})
	}
	// The CAS versions are part of the change identity. The same transition
	// can be retried after a definite conflict with newly acquired evidence.
	var parts []string
	for k, v := range delta.Assignments {
		parts = append(parts, fmt.Sprintf("assignment %x %d", k.ID(), v.Version))
		records, err := r.completionRecords(ctx, state, &versions, state.Assignments[k], v)
		if err != nil {
			return err
		}
		change.Records = append(change.Records, records...)
	}
	for k, v := range delta.Fences {
		parts = append(parts, fmt.Sprintf("fence %s %s %s %s %d %d %s %d", k.Member.Installation, k.Member.Member, k.Role, k.Target.Repo.Host, k.Target.Repo.ID, k.Target.Number, k.Target.Kind, v.Version))
	}
	slices.Sort(parts)
	encoded, err := json.Marshal(input)
	if err != nil {
		return err
	}
	id := reconciliationDigest(append([]string{"domain", fmt.Sprint(versions.Epoch), string(encoded)}, parts...)...)
	return r.write(ctx, id, reconstore.Expect{VersionSet: versions}, change)
}

func (r *reconciliationOwner) applyRetirement(ctx context.Context, fact assignment.Observation) error {
	scope := reconstore.Scope{Fences: []assignment.FenceKey{fact.Scope}}
	inhibition := reconstore.Inhibitor{Fence: fact.Scope}
	scope.Records = []reconstore.RecordKey{inhibition.Key()}
	state, versions, err := r.writer.Snapshot(ctx, scope)
	if err != nil {
		return err
	}
	row := state.Records[inhibition.Key()]
	if row.Value != nil {
		inhibition = row.Value.(reconstore.Inhibitor)
	}
	found := false
	for _, entry := range inhibition.Entries {
		if entry.Observation.Key == fact.Key {
			found = true
			break
		}
	}
	if !found {
		inhibition.Entries = append(inhibition.Entries, reconstore.Revocation{Observation: fact})
		id := reconciliationDigest("inhibit", fact.Key.Stream, fmt.Sprint(fact.Key.Sequence), fmt.Sprint(row.Version))
		if err = r.write(ctx, id, reconstore.Expect{VersionSet: versions}, reconstore.Delta{
			Records: []reconstore.Row{{Value: inhibition, Version: row.Version + 1}},
		}); err != nil {
			return err
		}
	}
	return r.drainRetirements(ctx, fact.Scope.Member)
}

// Startup and launch recovery call this before permitting any reservation.
func (r *reconciliationOwner) drainRetirements(ctx context.Context, member assignment.MemberKey) error {
	if r.memberDirectory != nil {
		bounded, cancel := context.WithTimeout(ctx, launchWindow)
		defer cancel()
		ctx = bounded
		dir := r.memberDirectory(member)
		if dir == "" {
			return badHandoff
		}
		gate, err := authorizationGate(ctx, dir)
		if err != nil {
			return err
		}
		defer gate.Close()
	}
	state, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member}})
	if err != nil {
		return err
	}
	pending := map[assignment.EffectID]bool{}
	for _, row := range state.Records {
		if wake, ok := row.Value.(reconstore.ThreadEffect); ok && wake.Native != nil && wake.Effect.Key.Thread.Member == member &&
			wake.Effect.State == assignment.EffectPending && wake.Native.Trigger != (reconstore.NativeThreadTarget{}) {
			pending[nativeWakeGeneration(state, wake)] = true
		}
	}
	for _, row := range state.Records {
		if wait, ok := row.Value.(reconstore.ThreadEffect); ok && wait.Native != nil &&
			wait.Effect.Key.Thread.Member == member && wait.Native.Withdrawal != (reconstore.NativeWaitWithdrawal{}) &&
			(!wait.Native.Withdrawn || pending[wait.Effect.Key.ID()]) {
			if err := r.commitNativeWithdrawal(ctx, member, wait.Effect.Key.ID()); err != nil {
				return err
			}
		}
	}
	for _, row := range state.Records {
		inhibition, ok := row.Value.(reconstore.Inhibitor)
		if !ok {
			continue
		}
		for _, entry := range inhibition.Entries {
			if !entry.Applied {
				if err = r.commitRetirement(ctx, entry.Observation); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (r *reconciliationOwner) commitRetirement(ctx context.Context, fact assignment.Observation) error {
	inhibition := reconstore.Inhibitor{Fence: fact.Scope}
	state, versions, err := r.writer.Snapshot(ctx, reconstore.Scope{
		Members: []assignment.MemberKey{fact.Scope.Member}, Fences: []assignment.FenceKey{fact.Scope}, Records: []reconstore.RecordKey{inhibition.Key()},
	})
	if err != nil {
		return err
	}
	row, exists := state.Records[inhibition.Key()]
	if !exists {
		return reconstore.ErrConflict
	}
	inhibition = row.Value.(reconstore.Inhibitor)
	for i, entry := range inhibition.Entries {
		if entry.Observation.Key != fact.Key {
			continue
		}
		if entry.Applied {
			return nil
		}
		delta, err := assignment.Reduce(state.State, fact)
		if err != nil {
			return err
		}
		inhibition.Entries[i].Applied = true
		records := []reconstore.Row{{Value: inhibition, Version: row.Version + 1}}
		projection, err := r.projectRecipients(ctx, state, &versions, delta)
		if err != nil {
			return err
		}
		records = append(records, projection...)
		records = append(records, subscriptionRecords(state, &versions, delta)...)
		id := reconciliationDigest("retire", fact.Key.Stream, fmt.Sprint(fact.Key.Sequence), fmt.Sprint(row.Version))
		return r.write(ctx, id, reconstore.Expect{VersionSet: versions}, reconstore.Delta{Delta: delta, Records: records})
	}
	return reconstore.ErrConflict
}

func reconciliationScope(scope observation.ScanScope) reconstore.ScanScope {
	return reconstore.ScanScope{Provider: string(scope.Provider), Identity: scope.Stream(), Repository: scope.Repo,
		Endpoint: scope.Endpoint, Workspace: scope.Workspace, Channel: scope.Channel, Filters: scope.Filters, Parent: scope.Root}
}

func subscriptionRecords(state reconstore.State, versions *reconstore.VersionSet, delta assignment.Delta) []reconstore.Row {
	var records []reconstore.Row
	for _, versioned := range state.Records {
		sub, ok := versioned.Value.(reconstore.Subscription)
		if !ok || !sub.Active {
			continue
		}
		next, changed := delta.Assignments[sub.Stream.Assignment]
		if changed && (!next.Subscription || next.Retired || next.Generation != sub.Stream.Generation) {
			sub.Active = false
			records = append(records, reconstore.Row{Value: sub, Version: versioned.Version + 1})
		}
	}
	for key, next := range delta.Assignments {
		old := state.Assignments[key]
		if next.Generation == 0 || !next.Subscription || next.Retired ||
			(old.Generation == next.Generation && old.Subscription) {
			continue
		}
		sub := assignmentSubscription(next)
		row := state.Records[sub.Key()]
		if row.Value != sub {
			versions.Records[sub.Key()] = row.Version
			records = append(records, reconstore.Row{Value: sub, Version: row.Version + 1})
		}
	}
	return records
}

func assignmentSubscription(row assignment.Assignment) reconstore.Subscription {
	return reconstore.Subscription{
		Stream: reconstore.StreamKey{Assignment: row.Key, Generation: row.Generation, Stream: "forge",
			Subscription: reconciliationDigest("subscription", fmt.Sprintf("%x", row.Key.ID()), fmt.Sprint(row.Generation))},
		Active: row.Subscription && !row.Retired, Evidence: row.Authority.Revision,
	}
}

func linkedChildReadScope(child assignment.AssignmentKey) reconstore.ScanScope {
	return reconstore.ScanScope{Provider: "github", Identity: fmt.Sprintf("%x", child.ID()),
		Repository: child.Target.Repo, Endpoint: "linked-author-binding"}
}

// linkApprovedPlan accepts only the caller's verified approval and distinct
// author request. The reducer connects their exact generations in one CAS.
func (r *reconciliationOwner) linkApprovedPlan(ctx context.Context, approval assignment.PlanApproval, read reconstore.ReadToken) error {
	keys := []assignment.AssignmentKey{approval.Parent.Assignment}
	if approval.Implementation != nil {
		keys = append(keys, approval.Implementation.Authority.Assignment)
	}
	scope := reconstore.Scope{Assignments: keys}
	for _, k := range keys {
		scope.Members = append(scope.Members, k.Member)
	}
	return r.update(ctx, scope, approval, read)
}

func (r *reconciliationOwner) completionRecords(ctx context.Context, state reconstore.State, versions *reconstore.VersionSet,
	old, next assignment.Assignment) ([]reconstore.Row, error) {
	if next.Generation == 0 {
		return nil, nil
	}
	stream := assignmentSubscription(next).Stream
	records, err := r.streamCompletionRecords(ctx, state, versions, old, next, stream)
	if err != nil || next.Parent == (assignment.PlanParent{}) {
		return records, err
	}
	// Existing mixed forge cursors and acknowledgments remain immutable.
	// Linked Slack continuations use their own comparable store ordering.
	stream.Stream = "linked-slack"
	slack, err := r.streamCompletionRecords(ctx, state, versions, old, next, stream)
	return append(records, slack...), err
}

func (r *reconciliationOwner) streamCompletionRecords(ctx context.Context, state reconstore.State, versions *reconstore.VersionSet,
	old, next assignment.Assignment, stream reconstore.StreamKey) ([]reconstore.Row, error) {
	separateSlack := next.Parent != (assignment.PlanParent{})
	slack := stream.Stream == "linked-slack"
	inStream := func(event assignment.Event) bool {
		return event.Generation == next.Generation && (!separateSlack || event.Ref.Recipient.Source.Slack.Valid() == slack)
	}
	cursor := reconstore.ApplicationCursor{Stream: stream}
	var firstOpen uint64
	for _, event := range next.Events {
		if inStream(event) &&
			(event.State == assignment.EventQueued || event.State == assignment.EventPending ||
				event.State == assignment.EventRejected && next.DeliveryUnresolved(event)) &&
			(firstOpen == 0 || event.Sequence < firstOpen) {
			firstOpen = event.Sequence
		}
	}
	var candidate reconstore.WorkAck
	var acks []reconstore.WorkAck
	for ref, event := range next.Events {
		if !inStream(event) || event.Receipt == (assignment.Digest{}) ||
			event.State != assignment.EventDelivered && (event.State != assignment.EventRejected || next.DeliveryUnresolved(event)) {
			continue
		}
		ack := reconstore.WorkAck{Stream: stream, Event: ref, Sequence: event.Sequence,
			State: event.State, Reason: event.Reason, Proof: event.Receipt}
		previous := old.Events[ref]
		newAck := slack || previous != event || previous.State == assignment.EventRejected && old.DeliveryUnresolved(previous)
		if newAck {
			acks = append(acks, ack)
		}
		if event.State == assignment.EventDelivered && !next.Retired && next.Subscription &&
			event.Revision == next.Revision && !event.SourceHeld && (newAck || state.Records[ack.Key()].Value != nil) &&
			ack.Sequence > candidate.Sequence && (firstOpen == 0 || ack.Sequence < firstOpen) && !supersededDelivery(next, event) {
			candidate = ack
		}
	}
	if len(acks) == 0 && candidate.Sequence == 0 {
		return nil, nil
	}
	scope := reconstore.Scope{}
	addMissing := func(key reconstore.RecordKey) {
		if _, known := versions.Records[key]; !known {
			scope.Records = append(scope.Records, key)
		}
	}
	for _, ack := range acks {
		addMissing(ack.Key())
	}
	if candidate.Sequence > 0 {
		addMissing(cursor.Key())
	}
	var extra reconstore.State
	if len(scope.Records) > 0 {
		var err error
		extra, _, err = r.writer.Snapshot(ctx, scope)
		if err != nil {
			return nil, err
		}
	}
	lookup := func(key reconstore.RecordKey) reconstore.Row {
		if row, ok := state.Records[key]; ok {
			return row
		}
		return extra.Records[key]
	}
	var records []reconstore.Row
	for _, ack := range acks {
		if lookup(ack.Key()).Value == nil {
			versions.Records[ack.Key()] = 0
			records = append(records, reconstore.Row{Value: ack, Version: 1})
		}
	}
	cursorRow := lookup(cursor.Key())
	if cursorRow.Value != nil {
		cursor = cursorRow.Value.(reconstore.ApplicationCursor)
	}
	if candidate.Sequence > cursor.Covered {
		cursor.Ack, cursor.Covered = candidate.Key().ID, candidate.Sequence
		versions.Records[cursor.Key()] = cursorRow.Version
		records = append(records, reconstore.Row{Value: cursor, Version: cursorRow.Version + 1})
	}
	return records, nil
}

func supersededDelivery(row assignment.Assignment, event assignment.Event) bool {
	for _, a := range row.Attempts {
		if a.Superseded && a.Reservation.Generation == event.Generation && a.Reservation.Revision == event.Revision &&
			slices.Contains(a.Reservation.Events, event.Ref) &&
			(a.Evidence[assignment.AttemptRunning] == event.Receipt || a.Evidence[assignment.AttemptFinished] == event.Receipt) {
			return true
		}
	}
	return false
}
