# Operator checklist

## Inspect first

- Use the selected Olympus checkout and [guided enrollment](../../../ENROLLMENT.md#guided-enrollment-from-the-cli). Check Git, Go, the sandbox CLI and the intended **guest** architecture. Check for existing build artifacts and local changes before rebuilding. Use the repository build script, prepare the matching kits, put the built binary first on PATH and run `olympus doctor`. A successful doctor check says nothing about an individual agent.
- Identify the host's private team Git directory and the product checkout for each member. Do not reuse the temporary preview. For an initialized team, run `olympus agent list --team "$team"`. For a known member use `olympus agent inspect "$handle" --team "$team"`. Keep raw inventory local. Check paths, permissions and presence of the private settings without printing their contents.
- Keep registration and token files outside all mounts. Work with absolute paths and names the operator selected. A new member needs a distinct checkout, sandbox, private state and App identities. Never reuse another member's credentials.

## Choose the next action

| Observed state | Next action |
| --- | --- |
| New team and agent | Follow guided enrollment steps 2–4. Prepare the separate team Git repository, dedicated product clone and private settings. Guided provisioning initializes the team. |
| Partway through registration | Reuse the same handle, team, checkout and private file. Resolve outstanding approvals before continuing. |
| Existing sandbox outside the roster | Follow [adoption](../../../ENROLLMENT.md#sandbox). Preview, compare the immutable sandbox ID with current inventory, and require an authorized apply for that exact ID. |
| Existing roster entry | Verify the existing member first. Never provision a replacement merely because readiness failed. |
| Host checkout | Follow [host enrollment](../../../ENROLLMENT.md#host-checkout) for observation only. Skip sandbox preparation, verification and attach. |

If a registration, identity or sandbox ID conflicts, stop before writes. For pending registration files or a failed creation, consult [recovery instructions](../../../ENROLLMENT.md#run-enrollment-steps-individually) and check actual inventory. Preserve locks, credentials and attempt files until ownership and outcomes are known.

## Guided provisioning

Use the checked-in [settings template](../../../federation/example/enrollment.env.example). Prepare only nonsecret configuration and file paths for an authorized new setup. Keep existing files intact on resume. Set runtime, owner, repository name, workspace, credentials directory and Slack workspace. Use literal absolute paths. Match the Git origin and confirm the chosen repository before granting access.

With the operator's authorization, run the following with the chosen values from the Olympus root.

```sh
olympus agent provision "$handle" --team "$team" --env-file "$private/enrollment.env"
```

- Keep the command alive while a GitHub browser callback is pending. The operator opens the approval link on the same host and installs the App on the selected repository.
- Follow CLI prompts for the Slack configuration token, App installation, app-level and bot token files and channel invitation. Ask only for confirmation of completed actions. Never send a test message as part of setup.
- A zero exit can mean the CLI is waiting for the operator. Rerun after the required state changes. If a prompt repeats without progress, diagnose it rather than looping. If enrollment was saved, switch to verification.

## Verify and try a task

```sh
olympus agent list --team "$team"
olympus agent verify "$handle" --team "$team" --ready
```

When readiness fails, check identity with plain `agent verify`. If identity matches and setup is incomplete or the sandbox restarted, check that the original sandbox is running with both kits and read-only team and factory mounts. For an authorized repair, run `olympus agent prepare "$handle" --team "$team"` and repeat the readiness check. Investigate provider or identity errors before retrying. Do not add a competing receiver.

For an interactive session provide `olympus agent run "$handle" --team "$team"` with actual shell-quoted values. Remind the user about runtime costs. Use [the first task](../../../WORKFLOWS.md#your-first-task) in a clean trial checkout, adapting the paths. Have the enrolled agent make the edit. Verify the host diff and whitespace, then leave the change for its owner. Do not stage, publish, merge or discard work without authorization. A roster entry or successful readiness check alone cannot prove the model ran.
