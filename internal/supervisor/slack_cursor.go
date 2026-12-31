package supervisor

import (
	"fmt"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/observation"
)

func (e *engine) slackThreadScope(s service, root string) (observation.ThreadScope, uint64) {
	member, epoch := assignment.MemberKey{Installation: "slack-history", Member: s.Handle}, uint64(1)
	if e.reconciliation != nil {
		member, epoch = e.reconciliation.member(s.Handle), e.reconciliation.epoch
	}
	return observation.ThreadScope{Member: member, Reader: s.Bot, Workspace: s.Workspace, Channel: s.Channel, Root: root}, epoch
}

func (c ReplyCursor) rootEvidence(scope observation.ThreadScope, epoch uint64, root message) (observation.ThreadState, error) {
	before := observation.NewThread(scope, epoch)
	if c.Evidence != nil && c.Evidence.Scope == scope && c.Evidence.Epoch == epoch {
		before = *c.Evidence
	}
	if root.Replies > 0 && root.LatestReply == "" {
		// Earlier adapters did not always include latest_reply. This
		// response can schedule a read but cannot certify C8 coverage.
		return before, nil
	}
	sample := observation.RootSample{Scope: scope, Epoch: epoch, Seq: threadReadSequence(before), Fresh: true,
		Metadata: observation.Field[observation.RootMetadata]{Status: observation.Known,
			Value: observation.RootMetadata{Count: uint64(root.Replies), Latest: root.LatestReply},
			Proof: reconciliationDigest("slack-root", root.Ts, fmt.Sprint(root.Replies), root.LatestReply)}}
	next, _, err := before.ObserveRoot(sample)
	return next, err
}

func threadReadSequence(state observation.ThreadState) uint64 {
	return 1 + max(state.Metadata.Seq, state.LastReplySeq, state.CompleteSeq)
}

func (c ReplyCursor) replyEvidence(scope observation.ThreadScope, epoch uint64, root message, rows []message, oldest string, complete bool, at time.Time) (observation.ThreadState, error) {
	before := observation.NewThread(scope, epoch)
	if c.Evidence != nil && c.Evidence.Scope == scope && c.Evidence.Epoch == epoch {
		before = *c.Evidence
	}
	read := observation.ReadToken{Scope: observation.ScanScope{Provider: observation.Slack, Member: scope.Member, Reader: scope.Reader,
		Workspace: scope.Workspace, Channel: scope.Channel, Root: scope.Root, Endpoint: "replies", Filters: oldest}, Epoch: epoch, Seq: threadReadSequence(before)}
	scan := observation.ReplyScan{Cursor: observation.NewCursor(read, oldest, c.Through), Checked: at}
	for _, row := range rows {
		source := slackSource(Policy{Workspace: scope.Workspace, Channel: scope.Channel}, row)
		revision := slackReviewEvent(scope.Member, source).Revision
		key := assignment.SlackKey{Workspace: scope.Workspace, Channel: scope.Channel, RootTS: scope.Root, MessageTS: row.Ts}
		scan.Replies = append(scan.Replies, observation.Reply{Key: key, Revision: revision, Proof: revision})
	}
	// A complete root-only result corroborates a fresh zero from history.
	// An incremental or paginated nonempty result supplies positive rows.
	if complete && oldest == "0" && len(rows) == 0 && root.Ts == scope.Root && (!root.ReplyCountKnown || root.Replies == 0) &&
		before.Metadata.Metadata.Verified() && before.Metadata.Metadata.Value.Count == 0 {
		scan.Cursor.Exhausted, scan.Cursor.Number = true, 2
		scan.Exhaustive = true
		scan.Before, scan.After = before.Metadata, before.Metadata
		scan.After.Seq = read.Seq + 1
		scan.After.Metadata.Proof = reconciliationDigest("slack-root-only", scope.Root, fmt.Sprint(read.Seq))
		scan.Proof = scan.After.Metadata.Proof
	}
	next, _, err := before.ReconcileReplies(scan)
	return next, err
}
