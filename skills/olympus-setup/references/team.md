# Design the first team

Inspect the team's existing `NORMS.md`, `LOOPS.md`, roles and member profiles. Follow [the team extension model](../../../FEDERATION.md). Keep this conversation short for one developer. Ask about decisions that affect their next task and reuse answers they have already given.

- Who implements and who reviews? A solo operator can review personally. For a pair, choose handles and runtimes independently. Check the pinned rules and local overrides. The [upstream review procedure](../../../NORMS.md#18-working-together-on-a-feature) allows authorized focused fixes under a short branch lock. Decide who independently checks that contribution.
- Who can push, approve, merge and deploy? Which actions require a human decision? What review count and checks apply to the exact revision?
- How should blocked work reach the operator? For unattended work, ask about working hours, spending limits and escalation. Keep interactive setup usable while those questions are open.

Offer a concise proposal in the team's own terms. Put decisions about authority in the team’s `NORMS.md`, recurring checks and handoffs in `LOOPS.md`, and member responsibilities in `team/<handle>/README.md`. Show the intended changes before applying them in the team checkout. Keep existing policies and the upstream pin intact. The example extension contains fictional names and rules.

Once initialized, verify what an engineer will read with `olympus team context "$team" engineer "$handle"`. Inspect locally and summarize the relevant rules. Documents do not grant permissions, enforce budgets or enable automation. Supervisor configuration is a separate operator decision.
