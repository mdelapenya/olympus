package supervisor

import (
	"context"
	"os/exec"
	"strings"
	"time"

	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
)

func teamIssueRelease(action reconpolicy.Action) reconpolicy.TeamReleaseKind {
	switch action {
	case reconpolicy.ImplementationAuthor:
		return reconpolicy.TeamIssueAuthor
	case reconpolicy.PlanAuthor:
		return reconpolicy.TeamPlanAuthor
	case reconpolicy.PlanReviewer:
		return reconpolicy.TeamPlanReviewer
	default:
		return 0
	}
}

func (rt *selectedRuntime) observeIssueRoleCheckout(ctx context.Context, p Policy, g SessionGrant, proof selectedExecutionProof) (nativeRoleEvidence, error) {
	if g.Scope != "team" {
		if rt.additionalRoles.attest == nil {
			return nativeRoleEvidence{}, errExecutionProfile
		}
		return rt.additionalRoles.attest(ctx, p, g)
	}
	kind := teamIssueRelease(proof.request.Action)
	if kind == 0 {
		return nativeRoleEvidence{}, errExecutionProfile
	}
	if err := p.ready(ctx); err != nil {
		return nativeRoleEvidence{}, err
	}
	check, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// The operator grants this canonical workspace. An author may retain a
	// checked-out branch descended from the pinned base or the owned PR head.
	// Plan turns require the exact base. This probe makes no checkout changes.
	const script = `test "$(pwd -P)" = "$1"
test -f "$2/NORMS.md"
test -f "$2/LOOPS.md"
test "$(git rev-parse --show-toplevel)" = "$1"
test "$(git remote get-url origin)" = "$3"
head=$(git rev-parse HEAD)
if test "$head" != "$4"; then
  test "$5" = implementation
  git symbolic-ref -q HEAD >/dev/null
  git merge-base --is-ancestor "$4" "$head"
fi
cat /proc/sys/kernel/random/boot_id
printf '%s\n' "$head"`
	origin := "https://github.com/" + g.Repo + ".git"
	out, err := exec.CommandContext(check, "sbx", "exec", "--no-progress", "-w", g.Workdir, p.Guest, "--", "sh", "-ec",
		script, "sh", g.Workdir, g.TeamDir, origin, g.Head, g.Phase).Output()
	boot, treeHead, ok := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if err != nil || !ok || !sessionUUID.MatchString(boot) || !sha.MatchString(treeHead) ||
		g.Phase == "plan" && treeHead != g.Head {
		return nativeRoleEvidence{}, offline
	}
	revision := g.Head
	if proof.request.Head != "" {
		if treeHead != proof.request.Head {
			return nativeRoleEvidence{}, changed
		}
		revision = treeHead
	}
	return nativeRoleEvidence{
		Boot: boot, TreeHead: treeHead,
		TeamRelease: reconpolicy.TeamReleaseRead{Kind: kind, State: reconpolicy.Verified},
		Native: reconpolicy.NativeRead{State: reconpolicy.Verified,
			Binding: reconpolicy.NativeBinding{Guest: p.Guest, Sandbox: p.SandboxID, Runtime: p.Runtime}},
		Checkout: reconpolicy.CheckoutRead{State: reconpolicy.Verified,
			Repo: proof.request.Target.Repo, Root: g.Workdir, Branch: proof.request.Branch, Revision: revision},
	}, nil
}
