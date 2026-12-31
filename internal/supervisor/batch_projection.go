package supervisor

import (
	"context"
	"fmt"
	"slices"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func assignmentRecipient(ref assignment.EventRef) reconstore.Recipient {
	return reconstore.Recipient{
		Delivery: reconstore.DeliveryKey{Source: ref.Recipient.Source, Revision: ref.Revision},
		Member:   ref.Recipient.Member,
	}
}

func terminalRecipient(row assignment.Assignment, event assignment.Event) (reconstore.Recipient, bool) {
	recipient := assignmentRecipient(event.Ref)
	if !event.Ref.Valid() {
		return recipient, false
	}
	switch event.State {
	case assignment.EventDelivered:
		recipient.State, recipient.Reason, recipient.Proof = event.State, "work-delivered", event.Receipt
	case assignment.EventRejected:
		if row.DeliveryUnresolved(event) {
			return recipient, false
		}
		recipient.State, recipient.Reason, recipient.Proof = event.State, event.Reason, event.Receipt
		if recipient.Proof == (assignment.Digest{}) && event.Reason == "retired" && row.Retired && event.Generation > 0 {
			recipient.Proof = reconciliationDigest("retired-assignment-event",
				fmt.Sprintf("%x", row.Key.ID()), fmt.Sprint(event.Generation), fmt.Sprintf("%x", event.Ref.ID()))
		}
	}
	return recipient, recipient.Proof != (assignment.Digest{})
}

func linkedSourceReceipt(row assignment.Assignment, attempt assignment.Attempt) (reconstore.Recipient, bool) {
	res := attempt.Reservation
	event := row.Events[res.Source]
	if row.Parent == (assignment.PlanParent{}) || res.Assignment != row.Key ||
		!res.SlackAuthority.Valid() || !res.SlackAuthority.Recipient.Source.Slack.Valid() ||
		res.SlackAuthority.Recipient.Member != row.Key.Member || res.Source.Recipient.Source.Forge.Kind != assignment.ForgeIssueComment ||
		!slices.Contains(res.Events, res.Source) || attempt.Evidence[assignment.AttemptStarting] == (assignment.Digest{}) ||
		attempt.Native == "" || event.State != assignment.EventDelivered ||
		event.Generation != res.Generation || event.Revision != res.Revision || event.Receipt == (assignment.Digest{}) ||
		event.Receipt != attempt.Evidence[assignment.AttemptRunning] && event.Receipt != attempt.Evidence[assignment.AttemptFinished] {
		return reconstore.Recipient{}, false
	}
	outcome := assignmentRecipient(res.SlackAuthority)
	outcome.State, outcome.Reason, outcome.Proof = assignment.EventDelivered, "linked-source-delivered", event.Receipt
	return outcome, true
}

// Project only exact terminal changes to existing recipient rows. An attempt
// with an unresolved start keeps its recipient open until durable evidence
// settles that original delivery.
func (r *reconciliationOwner) projectRecipients(ctx context.Context, state reconstore.State, versions *reconstore.VersionSet, delta assignment.Delta) ([]reconstore.Row, error) {
	outcomes := map[reconstore.RecordKey]reconstore.Recipient{}
	conflicts := map[reconstore.RecordKey]bool{}
	record := func(outcome reconstore.Recipient) {
		key := outcome.Key()
		if prior, exists := outcomes[key]; exists && prior != outcome {
			conflicts[key] = true
		}
		outcomes[key] = outcome
	}
	for k, next := range delta.Assignments {
		old := state.Assignments[k]
		for ref, event := range next.Events {
			outcome, known := terminalRecipient(next, event)
			if !known {
				continue
			}
			before, previouslyKnown := terminalRecipient(old, old.Events[ref])
			if previouslyKnown && before == outcome {
				continue
			}
			record(outcome)
		}
		if next.Parent == (assignment.PlanParent{}) {
			continue
		}
		if old.SlackAuthority.Valid() && old.SlackAuthority != next.SlackAuthority &&
			old.SlackAuthority.Recipient == next.SlackAuthority.Recipient &&
			old.Authority == next.Authority && old.Generation == next.Generation {
			event := next.Events[next.Authority]
			if event.State == assignment.EventQueued && event.AuthorityProof != (assignment.Digest{}) {
				outcome := assignmentRecipient(old.SlackAuthority)
				outcome.State, outcome.Reason = assignment.EventRejected, "linked-source-superseded"
				outcome.Proof = reconciliationDigest(outcome.Reason, fmt.Sprintf("%x", old.SlackAuthority.ID()),
					fmt.Sprintf("%x", next.SlackAuthority.ID()), fmt.Sprintf("%x", event.AuthorityProof))
				record(outcome)
			}
		}
		type launchReceipt struct {
			ordinal uint64
			outcome reconstore.Recipient
		}
		initial := map[reconstore.RecordKey]launchReceipt{}
		for _, attempt := range next.Attempts {
			outcome, known := linkedSourceReceipt(next, attempt)
			if !known {
				continue
			}
			key := outcome.Key()
			ordinal := attempt.Reservation.Attempt
			if prior, exists := initial[key]; !exists || ordinal < prior.ordinal {
				initial[key] = launchReceipt{ordinal: ordinal, outcome: outcome}
			}
		}
		for _, receipt := range initial {
			record(receipt.outcome)
		}
	}
	if len(outcomes) == 0 {
		return nil, nil
	}
	scope := reconstore.Scope{}
	for key := range outcomes {
		if _, known := versions.Records[key]; !known {
			scope.Records = append(scope.Records, key)
		}
	}
	var extra reconstore.State
	if len(scope.Records) > 0 {
		var err error
		extra, _, err = r.writer.Snapshot(ctx, scope)
		if err != nil {
			return nil, err
		}
	}
	var records []reconstore.Row
	for key, next := range outcomes {
		row, known := state.Records[key]
		if !known {
			row = extra.Records[key]
		}
		prior, ok := row.Value.(reconstore.Recipient)
		if conflicts[key] || !ok || prior.Member != next.Member || prior.Delivery != next.Delivery ||
			prior.State == assignment.EventDelivered || prior.State == assignment.EventRejected {
			continue
		}
		versions.Records[key] = row.Version
		records = append(records, reconstore.Row{Value: next, Version: row.Version + 1})
	}
	return records, nil
}
