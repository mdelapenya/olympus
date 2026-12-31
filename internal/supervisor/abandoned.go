package supervisor

import (
	"context"
	"os/exec"
	"time"
)

const transferReason = "interrupted review transferred to native session"

// Do not infer death from a missed heartbeat. The guest worker and its model
// inherit the same exclusive lock. A saved result belongs to reconciliation.
func idleReview(ctx context.Context, p Policy, j Job) error {
	req := request{Repo: p.Repo, Head: j.Head, Base: j.Base, Runtime: p.Runtime, Execution: j.Execution, Seconds: p.TimeoutSeconds}
	check, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(check, "sbx", "exec", "--no-progress", p.Guest, "--", "sh", "-ec", `
cd "$HOME/.local/state/olympus/executions"
exec 9<"$HOME"
flock -n 9
test ! -e "$1.json"
test ! -L "$1.json"
echo idle
`, "sh", key(req))
	if out, err := cmd.Output(); err != nil || string(out) != "idle\n" {
		return interrupted
	}
	return nil
}

func (row bead) expiredReview(j Job, now time.Time) bool {
	return row.Status == "in_progress" && row.Description == j.Execution && row.Revision != "" && !row.Lease.IsZero() && !row.Lease.After(now)
}

// Close the exact revision observed before the guest probe. A renewed or
// reassigned lease makes the compare-and-swap fail. A lost close response
// can only be replayed for our own matching transfer.
func (b beads) transferExpired(ctx context.Context, j Job, probe func() error) error {
	row, err := b.lookup(ctx, j)
	if err != nil {
		return err
	}
	if row.Status == "closed" && row.Description == j.Execution && row.CloseReason == transferReason {
		return nil
	}
	if !row.expiredReview(j, time.Now()) {
		return ownership
	}
	if err = probe(); err != nil {
		return err
	}
	return b.run(ctx, nil, "close", j.Bead, "--if-revision", row.Revision, "--reason", transferReason)
}

func (e *engine) transferReview(ctx context.Context, p Policy, r Receipt, j *Job) error {
	// The scanner creates a placeholder before the Slack request arrives.
	// No claim exists until the durable transition to starting.
	if j.Number == r.PR && j.Phase == "waiting" && j.Request == "" && j.Thread == "" && j.Started.IsZero() &&
		j.Attempts == 0 && j.Preparations == 0 && !j.Revoked && !j.Inherited && j.ReplyID == 0 &&
		j.Verdict == "" && j.ExpectedVerdict == "" && j.PublicationDigest == "" && j.Link == "" {
		return nil
	}
	if !interruptedReview(j, r) {
		return interrupted
	}
	if e.native.canReplace(j, r) {
		return e.store.close(ctx, *j, transferReason)
	}
	b, ok := e.store.(beads)
	if !ok || j.Bead != "review-"+j.Execution || j.Number != r.PR || j.ExpectedVerdict != "" || j.PublicationDigest != "" || j.Link != "" {
		return interrupted
	}
	return b.transferExpired(ctx, *j, func() error {
		if err := e.ready(ctx); err != nil {
			return err
		}
		if e.paused() {
			return changed
		}
		return idleReview(ctx, p, *j)
	})
}
