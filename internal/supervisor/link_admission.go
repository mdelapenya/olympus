package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

// The private author grant can select a plan explicitly. Older enrollments
// can also identify it through one reciprocal private reviewer grant for the
// same issue and base. Provider read failure cannot switch either to direct.
func (rt *selectedRuntime) implementationPlanParent(k assignment.AssignmentKey, g SessionGrant, base string) (assignment.AssignmentKey, error) {
	if k.Role != assignment.Author || k.Phase != assignment.Implementation || g.Scope != "team" {
		return assignment.AssignmentKey{}, nil
	}
	parent := assignment.AssignmentKey{Role: assignment.Reviewer, Phase: assignment.Plan, Target: k.Target}
	if g.PlanReviewer != "" {
		if rt.members[g.PlanReviewer] == nil || rt.config.Members[g.PlanReviewer].Primary != g.Repo {
			return assignment.AssignmentKey{}, errPlanRoleProof
		}
		parent.Member = rt.owner.member(g.PlanReviewer)
		return parent, nil
	}
	author := rt.config.Members[k.Member.Member]
	for handle, f := range rt.members {
		if handle == k.Member.Member || rt.config.Members[handle].Primary != g.Repo {
			continue
		}
		var candidate SessionGrant
		err := readPrivate(filepath.Join(f.dir, "session.json"), &candidate)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return assignment.AssignmentKey{}, errors.Join(errPlanRoleProof, err)
		}
		if candidate.Role != "reviewer" || candidate.Phase != "plan" || candidate.Repo != g.Repo ||
			candidate.Issue != g.Issue || candidate.Head != base || candidate.Sender != author.Bot {
			continue
		}
		member := rt.owner.member(handle)
		p, _, err := rt.currentSlackRole(f, member)
		if err != nil {
			return assignment.AssignmentKey{}, errors.Join(errPlanRoleProof, err)
		}
		live, err := selectedSessionConfig(f.dir, p)
		if err != nil || live == nil || *live != candidate || parent.Member.Valid() {
			return assignment.AssignmentKey{}, errors.Join(errPlanRoleProof, err)
		}
		parent.Member = member
	}
	if !parent.Member.Valid() {
		return assignment.AssignmentKey{}, nil
	}
	return parent, nil
}

func (rt *selectedRuntime) classifyImplementationSource(ctx context.Context, k assignment.AssignmentKey, g SessionGrant,
	ref assignment.EventRef, rec reconstore.Recipient, base string) (bool, error) {
	if k.Role != assignment.Author || k.Phase != assignment.Implementation || g.Scope != "team" {
		return false, nil
	}
	state, _, err := rt.owner.writer.Snapshot(ctx, executionScope(k))
	if err != nil {
		return true, err
	}
	row := state.Assignments[k]
	if row.Parent != (assignment.PlanParent{}) && (g.PlanReviewer == "" || g.PlanReviewer == row.Parent.Assignment.Member.Member) &&
		row.SlackAuthority == ref && !row.Retired {
		return true, rt.owner.slackDisposition(ctx, rec, assignment.EventQueued, "linked-plan-source")
	}
	parent, err := rt.implementationPlanParent(k, g, base)
	if err != nil || parent.Valid() || row.Parent != (assignment.PlanParent{}) && !row.Retired {
		return true, errors.Join(err, rt.owner.slackDisposition(ctx, rec, assignment.EventPending, "implementation-plan-pending"))
	}
	return false, nil
}
