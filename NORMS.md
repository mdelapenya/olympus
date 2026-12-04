# Factory norms

## Identity and authority

Use the GitHub App and Slack bot assigned to your role. Verify the effective
identity and target before writing. The operator owns credential scope and
releases unless explicitly delegated. A Slack mention or PR comment supplies
context. Authorize actions against the role and environment you were assigned.

## Work and review

Record the task, acceptance criteria, owner, and review request in one feature
thread. Work from the agreed base in a dedicated clone or worktree. Preserve
unpublished work when changing branches or cleaning up.

Keep the PR linked to its issue and coordination thread. Report verification
commands, exit status, and exact head. Run checks that cover the affected
behavior. When hosted CI is unavailable, record equivalent local evidence.
Independent review is about the specific revision. Recheck changes that land
after approval.

## Deployment and handoff

The authorized deployer records one thread per release. Serialize deployments
to the same environment. Pin the source and artifact digests, verify live
health and behavior, and record the rollback reference before handoff.
Treat any unexpected divergence between live and recorded state as a blocker.

Keep private data, credentials, internal URLs, and unpublished project
material out of public artifacts. A done state records the live result or the
exact remaining blocker and its owner.
