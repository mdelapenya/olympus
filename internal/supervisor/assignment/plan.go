package assignment

type PlanParent struct {
	Assignment AssignmentKey
	Generation Generation
}

type PlanLink struct {
	Child           AssignmentKey
	ChildGeneration Generation
	Event           EventRef `json:",omitzero"`
	Invalidation    Digest   `json:",omitzero"`
	Proposal        Digest
	Base            string
	Approval        Digest
	Sequence        uint64
	ChildReadOrder  uint64 `json:",omitempty"`
	WaitingReason   string
}

// PlanApproval carries independently verified reviewer evidence. Implementation
// is an independent author authorization and may be absent while it is sought.
type PlanApproval struct {
	Parent         PlanParent
	Proposal       Digest
	Base           string
	Approval       Digest
	Sequence       uint64
	ChildReadOrder uint64
	Implementation *Request
	WaitingReason  string
}

func (PlanApproval) assignmentInput() {}

// LinkedFollowup queues a successor of the implementer's Slack source under
// the same linked generation and its independently verified forge decision.
type LinkedFollowup struct {
	Request        Request
	Parent         PlanParent
	ApprovalEvent  EventRef
	SlackAuthority EventRef
}

func (LinkedFollowup) assignmentInput() {}

func (r reduction) linkedFollowup(input LinkedFollowup) error {
	auth := input.Request.Authority
	row := r.assignment(auth.Assignment)
	trigger, original := auth.Event.Recipient.Source.Slack, input.SlackAuthority.Recipient.Source.Slack
	next, nextErr := ParseSlackStamp(trigger.MessageTS)
	prior, priorErr := ParseSlackStamp(original.MessageTS)
	if auth.State != Allow || !row.active() || !row.Subscription || input.Request.Generation != row.Generation ||
		input.Parent == (PlanParent{}) || input.Parent != row.Parent || row.Authority != input.ApprovalEvent ||
		row.SlackAuthority != input.SlackAuthority || !original.Valid() || !trigger.Valid() ||
		trigger.Workspace != original.Workspace || trigger.Channel != original.Channel || trigger.RootTS != original.RootTS ||
		nextErr != nil || priorErr != nil || next.Compare(prior) <= 0 {
		return ErrStale
	}
	if err := r.canExecute(row); err != nil {
		return err
	}
	// This is an event on the existing assignment. Its Slack source must
	// not replace the forge authority or the original Slack grant.
	return r.request(input.Request, PlanParent{})
}

func (r reduction) approve(input PlanApproval) error {
	parent := input.Parent.Assignment
	if !parent.Valid() || parent.Role != Reviewer || parent.Phase != Plan ||
		input.Proposal == (Digest{}) || input.Base == "" || input.Approval == (Digest{}) || input.Sequence == 0 {
		return ErrInvalid
	}
	row := r.assignment(parent)
	if !row.active() || row.Generation != input.Parent.Generation || row.Revision.Plan != input.Proposal ||
		row.Revision.Base != input.Base {
		return ErrStale
	}
	if err := r.canExecute(row); err != nil {
		return err
	}
	previous := row.PlanLinks[row.Generation]
	if input.Sequence < previous.Sequence || input.Implementation != nil && input.ChildReadOrder < previous.ChildReadOrder {
		return nil
	}
	if input.Sequence == previous.Sequence && (input.Approval != previous.Approval ||
		input.Proposal != previous.Proposal || input.Base != previous.Base) {
		return ErrConflict
	}
	if previous.Invalidation != (Digest{}) && input.Sequence <= previous.Sequence {
		return nil
	}
	link := previous
	link.Invalidation = Digest{}
	link.Proposal, link.Base, link.Approval, link.Sequence = input.Proposal, input.Base, input.Approval, input.Sequence
	link.WaitingReason = input.WaitingReason
	if input.Implementation == nil {
		if link.WaitingReason == "" {
			return ErrInvalid
		}
		// If approval for this proposal was already applied, a repeat lacking
		// the implementation payload leaves the existing link intact.
		if link.ChildGeneration != 0 && previous.Proposal == input.Proposal &&
			previous.Base == input.Base && previous.Approval == input.Approval && previous.WaitingReason == "" {
			return nil
		}
	} else {
		if err := r.linkChild(input, &link); err != nil {
			return err
		}
	}
	row.Turn = TurnFinished
	if link == previous && r.current.Assignments[parent].Turn == TurnFinished {
		return nil
	}
	row.PlanLinks[row.Generation] = link
	return r.writeAssignment(row)
}

func (r reduction) linkChild(input PlanApproval, link *PlanLink) error {
	request := *input.Implementation
	auth := request.Authority
	child := auth.Assignment
	parent := input.Parent.Assignment
	if !child.Valid() || child.Phase != Implementation || child.Role != Author || child.Target != parent.Target ||
		child.Member.Installation != parent.Member.Installation || child.Member == parent.Member ||
		auth.Revision.Plan != input.Proposal || auth.Revision.Base != input.Base ||
		auth.Event.Recipient.Source.Forge == (ForgeKey{}) {
		return ErrInvalid
	}
	if link.Child != (AssignmentKey{}) && link.Child != child {
		return ErrConflict
	}
	link.Child = child
	childRow := r.assignment(child)
	if link.ChildGeneration != 0 && (!childRow.active() || childRow.Generation != link.ChildGeneration ||
		childRow.Parent != input.Parent) {
		link.WaitingReason = "linked-generation-retired"
		return nil
	}
	if childRow.active() && childRow.Parent != input.Parent {
		link.WaitingReason = "implementation-already-linked"
		return nil
	}
	if input.ChildReadOrder != 0 && request.RevisionOrder != input.ChildReadOrder {
		return ErrInvalid
	}
	if childRow.active() && auth.State == Allow {
		sameApproval := childRow.Authority == auth.Event
		edited := sameApproval && childRow.SlackAuthority != request.SlackAuthority
		if edited && !childRow.canReplaceLinkedSource(request, input.ChildReadOrder) {
			link.WaitingReason = "implementation-source-change-unverified"
			return nil
		}
		changed := childRow.Revision != auth.Revision || childRow.Binding != request.Binding || childRow.Grant != auth.Grant
		// Read order and approval comment identity are separate. A zero stored
		// child read order identifies the legacy comment-ID domain.
		importOrder := input.ChildReadOrder != 0 && link.ChildReadOrder == 0
		if changed || edited || importOrder {
			if changed && childRow.Binding != (PRBinding{}) && request.Binding == (PRBinding{}) {
				link.WaitingReason = "implementation-binding-unverified"
				return nil
			}
			if !importOrder && request.RevisionOrder <= childRow.RevisionOrder {
				link.WaitingReason = "implementation-revision-unverified"
				return nil
			}
			var retained EventRef
			if sameApproval {
				// Keep the approval trigger while fencing reservations made
				// with its previous checkout or exact Slack revision.
				retained = auth.Event
			}
			err := r.reviseOrdered(RevisionUpdate{
				Assignment: child, Generation: childRow.Generation, Sequence: request.RevisionOrder,
				Grant: auth.Grant, Revision: auth.Revision, Binding: request.Binding, Proof: auth.Proof,
			}, importOrder, retained, edited)
			if err == ErrHeld {
				link.WaitingReason = "implementation-authority-held"
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	if err := r.request(request, input.Parent); err != nil {
		return err
	}
	childRow = r.assignment(child)
	event := childRow.Events[auth.Event]
	switch event.State {
	case EventQueued, EventDelivered:
		link.ChildGeneration, link.WaitingReason, link.Event = event.Generation, "", auth.Event
		if input.ChildReadOrder != 0 && link.ChildReadOrder < childRow.RevisionOrder {
			link.ChildReadOrder = childRow.RevisionOrder
		}
	default:
		link.WaitingReason = event.Reason
		if link.WaitingReason == "" {
			link.WaitingReason = "implementation-event-unverified"
		}
	}
	return nil
}

func (row Assignment) canReplaceLinkedSource(request Request, readOrder uint64) bool {
	ref := row.SlackAuthority
	event := row.Events[row.Authority]
	if readOrder == 0 || !ref.Valid() || !request.SlackAuthority.Valid() ||
		!ref.Recipient.Source.Slack.Valid() || ref.Recipient != request.SlackAuthority.Recipient ||
		event.State != EventQueued || event.SourceHeld ||
		event.Generation != row.Generation || event.Receipt != (Digest{}) {
		return false
	}
	for _, attempt := range row.Attempts {
		if !attempt.includes(event) {
			continue
		}
		if attempt.State != AttemptReserved && attempt.State != AttemptRejected {
			return false
		}
	}
	return true
}

func (r reduction) invalidateChild(row Assignment, reason string) error {
	link := row.PlanLinks[row.Generation]
	if link.ChildGeneration == 0 {
		return nil
	}
	child := r.assignment(link.Child)
	if !child.active() || child.Generation != link.ChildGeneration ||
		child.Parent != (PlanParent{row.Key, row.Generation}) {
		return nil
	}
	child.Subscription = false
	child.cancelUnstarted(reason, EventPending)
	return r.writeAssignment(child)
}

// PlanInvalidation records a positive change to a freshly observed plan or
// withdrawal of its exact prior decision. Revision order belongs to issue
// detail reads, independently of the provider comment ordering.
type PlanInvalidation struct {
	Parent            PlanParent
	Previous, Current Revision
	Approval, Proof   Digest
	RevisionOrder     uint64
}

func (PlanInvalidation) assignmentInput() {}

func (r reduction) invalidatePlan(input PlanInvalidation) error {
	k := input.Parent.Assignment
	if !k.Valid() || k.Role != Reviewer || k.Phase != Plan || input.Parent.Generation == 0 ||
		input.RevisionOrder == 0 || input.Proof == (Digest{}) || !validRevision(k, input.Current) {
		return ErrInvalid
	}
	parent := r.assignment(k)
	if !parent.active() || parent.Generation != input.Parent.Generation || parent.Revision != input.Previous ||
		input.RevisionOrder < parent.RevisionOrder || !r.fence(k.Fence()).permitsCurrent() {
		return ErrStale
	}
	link := parent.PlanLinks[parent.Generation]
	if link.Approval != input.Approval {
		return ErrStale
	}
	if parent.Revision == input.Current && (link.Invalidation != (Digest{}) || input.Approval == (Digest{})) {
		return nil
	}
	if parent.Revision != input.Current {
		parent.cancelUnstarted("plan-superseded", EventPending)
		parent.Revision = input.Current
	}
	parent.RevisionOrder = input.RevisionOrder
	if input.Approval != (Digest{}) {
		link.Invalidation = input.Proof
		link.WaitingReason = "plan-approval-withdrawn"
		parent.PlanLinks[parent.Generation] = link
		if link.ChildGeneration > 0 {
			child := r.assignment(link.Child)
			if child.active() && child.Generation == link.ChildGeneration && child.Parent == input.Parent {
				child.Subscription = false
				child.cancelUnstarted("plan-approval-withdrawn", EventRejected)
				child.proveRejections("plan-approval-withdrawn", input.Proof)
				if err := r.writeAssignment(child); err != nil {
					return err
				}
			}
		}
	}
	return r.writeAssignment(parent)
}
func (r reduction) checkParent(row Assignment) error {
	if row.Parent == (PlanParent{}) {
		return nil
	}
	parent := r.assignment(row.Parent.Assignment)
	link := parent.PlanLinks[row.Parent.Generation]
	// Plan retirement fences starts even if the child reservation was never
	// materialized or another runtime still holds a ticket.
	if !parent.active() || parent.Generation != row.Parent.Generation ||
		link.Child != row.Key || link.ChildGeneration != row.Generation || link.WaitingReason != "" || link.Invalidation != (Digest{}) ||
		link.Event != (EventRef{}) && link.Event != row.Authority ||
		link.Proposal != parent.Revision.Plan || link.Base != parent.Revision.Base ||
		link.Proposal != row.Revision.Plan || link.Base != row.Revision.Base ||
		!r.fence(parent.Key.Fence()).permitsCurrent() {
		return ErrHeld
	}
	return nil
}
