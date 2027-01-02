---
name: olympus-setup
description: Guide a developer through trying Olympus locally, setting up their first coding agent or reviewer, or resuming an incomplete Olympus enrollment. Use for Olympus onboarding, not for routine task dispatch or changes to a running supervisor.
---

# Set up Olympus

Work from the trusted Olympus checkout on the operator's host. Use the user's language. Resolve the repository root with Git and confirm it contains `cmd/olympus`, `ENROLLMENT.md` and `federation/example`. Run commands there. Resolve skill references from `skills/olympus-setup` in that checkout, even when discovered through a symlink. If opened in a product checkout, locate the intended Olympus clone before making changes.

## Choose a starting point

Use the request and existing state. If the goal is unclear, offer these choices in one short question.

- **Try the CLI** with Git and Go only. Show what an agent would read and which permissions it would request.
- **Set up a real agent** for a repository. The developer can review the first change personally or add a second agent.
- **Continue setup** for an existing team. Ask for the team directory and handle if unknown.

For a browser-only tour, offer [the simulated review](https://mdelapenya.xyz/olympus/). Do not require a tour or preview before a real setup.

## Try it locally

Check Git and Go. Use Go 1.25.6 as in the project build. From the repository root run:

```sh
sh skills/olympus-setup/scripts/preview.sh
```

The first build may download dependencies. The script creates and removes a temporary team and product repository. Point out the added engineering rule, the planned repository, Slack scopes and empty roster. No identities were registered and no sandbox agent ran. Stop here for a preview request. Offer [the manual exercise](../../README.md#try-the-cli-without-accounts) if the user wants to edit the sample themselves.

## Run or resume real setup

Read [the operator checklist](references/enrollment.md) and the relevant section of [ENROLLMENT.md](../../ENROLLMENT.md). Use the CLI for discovery, registration, binding, verification and repair. Do not invent flags or implement a second enrollment state machine.

1. Find out which repository, team location, runtime and agents the developer wants. Offer one engineer, an engineer and independent reviewer, or a custom roster. Explain the current requirements before asking for configuration. A real sandbox needs Docker Sandboxes, GitHub and Slack Apps and a runtime login. No public server or supervisor is required for interactive work.
2. Inspect what already exists and propose the smallest remaining steps. Show the planned identities, directories, sandbox names, repository and channel. Distinguish the host from the guests. Only carry out approved changes. Get approval for new external registrations, installations, sandbox creation or writes beyond the agreed scope before they happen.
3. For a new team or a request about its rules, use [team decisions](references/team.md). Preserve existing local norms and loops. Finish one member and verify it before moving to the next.
4. Keep credentials in the operator's private files. Never ask for tokens in chat, display secret values, source the environment file or copy credentials into a checkout. Have the operator perform browser approvals and enter secrets directly into their private files.
5. Check readiness and guide the first task. When interactive login is needed, give the exact attach command in a separate terminal. Keep the setup session available. Offer [Observatory](../../observatory/README.md#watch-your-first-agent) on the host. Start it only if requested and avoid a duplicate server.

## Hand back a verifiable result

Report the chosen team path, handles, checks actually run and any outstanding action. Distinguish a preview, a saved enrollment, a ready receiver and a completed task. When blocked, give the failed step, a sanitized diagnostic and the next safe command. Resume from the saved CLI state when the operator returns. Leave no private handoff file in the repository.
