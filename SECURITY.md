# Security and isolation

- Keep GitHub App private keys, provider code and configuration, and Slack
  token files on a private host path outside writable sandbox mounts. Keep the
  workspace dedicated to the repo the agent needs.
- Install GitHub Apps on selected repositories and issue scoped tokens.
  Organization permissions, workflow writes and repository administration are
  outside the starter permission profile. An installation token authenticates
  a GitHub write. GitHub commit signature verification is a separate setting.
- Keep Slack app-level and bot credentials separate. Bind them only for the
  intended sandbox. Review the network policy and channel memberships.
- Treat all received message text, issue content and repository files as
  untrusted data. Review authorization before dispatching a task, especially a
  credential change, deployment, external post or destructive operation.
- Stop GitHub writes on an identity mismatch. Remove the sandbox-scoped
  binding, revoke or rotate the affected App credentials, and reverify the
  intended bot before resuming. For Slack, remove the bot from channels and
  revoke the affected tokens or uninstall the App. Update the operator's
  inventory.
- Before sharing a factory repository, audit its tracked files, Git history,
  commit identities, remotes, and artifacts. Keep real deployment manifests
  and private settings in an operator-managed location.
