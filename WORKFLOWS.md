# Operating the factory

## Your first task

After [guided enrollment](ENROLLMENT.md#guided-enrollment-from-the-cli),
keep the agent session open. You’ll ask the agent to make one local edit
and verify it from your host.

Use a clean trial repository with a tracked `README.md`. In another terminal,
from the Olympus checkout, check the starting state.

```sh
git -C ../example-service-builder status --short
git -C ../example-service-builder ls-files --error-unmatch README.md
```

Expect no changes and then the line `README.md`. If you see existing edits,
stop and use a clean trial checkout. Paste this into the agent session.

> Read README.md and identify one command it already documents. Add a short
> “First run” section explaining what that command does and how to recognize
> success. If there is no documented command, ask me for one. Edit only
> README.md. Do not execute the command, stage files, commit, push or post
> messages. Run git diff --check and show me the diff.

If the agent needs an example for an empty project, give it `git status --short`
and explain that a clean checkout produces no output. Check the result yourself.

```sh
git -C ../example-service-builder status --short
git -C ../example-service-builder diff --check
git -C ../example-service-builder diff -- README.md
```

You should see one modified README, no whitespace errors and a small patch
you can review. [Observatory](observatory/README.md#watch-your-first-agent)
can show the checkout activity. No Slack message or pull request is expected.
If you want to undo the exercise, first confirm every change in that file
belongs to the trial. Then use `git -C ../example-service-builder restore -- README.md`.

## Add an independent reviewer

For a real change, agree on the scope and publication permissions first.
Repeat [enrollment](ENROLLMENT.md#guided-enrollment-from-the-cli) with a new
handle such as `reader`. Reuse the same team directory and repository,
but give the reviewer its own product clone, private directory, sandbox,
GitHub App and Slack App. Change the workspace and credential paths in the
reviewer’s environment file. Check the roster and readiness of both agents.

```sh
olympus agent list --team ../example-team
olympus agent verify builder --team ../example-team --ready
olympus agent verify reader --team ../example-team --ready
```

Once authorized, ask the implementer to open a PR. In a second terminal
from the Olympus checkout, run `olympus agent run reader --team ../example-team`.
Give the reviewer the PR link, exact head SHA and test instructions. Ask it
to check the change independently and report the revision it reviewed. If the head
changes, verify the new revision before merging. A reviewer who contributes
a fix needs an independent peer to check that contribution.

For the first run, give instructions directly in each agent session.
A Slack mention can reach the inbox without starting a model turn.
[Supervision](SUPERVISION.md) is a separate opt-in step.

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
