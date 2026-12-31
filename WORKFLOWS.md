# Operating the factory

## Roles and authority

| Role | Responsibility |
| --- | --- |
| Operator | Enrolls and removes agents, sets network and credential policies, and assigns release authority |
| Implementer | Makes scoped changes and records what was tested |
| Reviewer | Checks the exact head revision independently and reports findings |
| Coordinator | Routes work and follows up on blocked items using the operator's policy |

One person can fill several roles. Give agents separate app identities and
document where each may act. A message in a project channel carries context.
The role policy determines who can approve an action. Define your escalation
path before granting write or deployment access.

## Change and review loop

1. Claim work from an issue or an authorized operator request. Record the
   plan, scope and success checks on the GitHub issue. Discuss the plan
   there and use a single Slack mention to share the comment link. For
   planning-only work, stop here until implementation is authorized.
2. Start from the agreed base in a dedicated clone or use `scripts/wt.sh` to create a worktree. Check your
   bot identity and the target repo before posting, committing or pushing.
3. Open a PR with the relevant checks and their results on the exact head.
   Record local checks when hosted CI is unavailable. Unavailable checks do
   not count as passing.
4. Follow the team's [review handoff](NORMS.md#slack-first-teams). The
   independent reviewer publishes an exact-head verdict on GitHub and
   links it in the original thread. With confirmed coverage, link fixes
   on the PR and let the existing watch deliver subsequent revisions.
5. The authorized merger verifies the required reviews and checks. After
   merging, close the loop in the same thread and clean up disposable
   checkouts. Preserve unpublished work.

## Coordination and operations

See [norms](NORMS.md), [loops](LOOPS.md), and the [PR tools](scripts/pr-watch.md).
Use one thread per work item. A useful handoff names the owner, current state,
exact revision, evidence, and the next required action. Follow Slack mention
delivery separately from acknowledgement of work. Choose one receiver per
bot. The starter's listener reports events and exits. A human or your own
supervisor decides whether and how to resume an agent.

For an automated operator loop, periodically run the GitHub identity probe
from each active sandbox. Check access to an expected private repository as
well as the bot login. Record failures and pause writes when the observed
identity differs. Follow your site's own scheduling and escalation process.

For a release loop, give a designated operator explicit environment access,
serialize deployments with one lock, tag the exact verified revision, retain
rollback information, and record the result in one channel thread. Use only
your own environment-specific deployment runbooks.
