# Enroll an agent

Use one GitHub App and one Slack App per agent. A sandbox name can differ
from the agent handle; runtime (`codex` or `claude`) is independent of the target. Pick your
GitHub owner, repository, sandbox and bot names before enrolling. The values
below are examples.

## Docker Sandboxes requirements

Olympus reads the local daemon through the [Docker sandbox Go SDK](https://github.com/docker/sandbox-sdk).
The daemon must serve the local `/v0` API. Run `olympus doctor` to check access.
On Docker Sandboxes v0.55.0, enable `platform.allowExperimentalFeatures` and
`feature.public-api` with `sbx settings set <key> true`, then run
`sbx daemon restart` when it is safe to interrupt sandbox work.

Keep `sbx` on PATH for environment templates, network allow rules,
command-backed GitHub credentials and sandbox-scoped Slack credential writes.
The SDK also handles guest commands, scoped placeholder lookup and interactive
kit launch when the backend supports them. Older local backends can require
`sbx exec`, `sbx secret ls` or `sbx run` for these operations.
Olympus checks the enrolled sandbox ID before using these compatibility paths.
It does not retry a command after a guest exit or a lost connection.

## Guided enrollment from the CLI

Start in the Olympus checkout with Git, Go 1.27.5 and a signed-in Docker
Sandboxes installation. Use a lowercase handle such as `builder` consistently
for enrollment, the team profile and the private Observatory mapping.
Replace `example-org/example-service` with a repository you can clone.

```sh
scripts/build-observatory-go.sh
sh scripts/prepare-agent-kits.sh amd64 # use arm64 for an arm64 sandbox
export PATH="$PWD/build/olympus:$PATH"
olympus doctor
git init ../example-team
git clone https://github.com/example-org/example-service.git ../example-service-builder
private="$HOME/.config/olympus/builder"
mkdir -p -m 700 "$private" "$private/credentials"
test -e "$private/enrollment.env" || install -m 600 federation/example/enrollment.env.example "$private/enrollment.env"
```

Edit `$private/enrollment.env`, your private copy of the
[template](federation/example/enrollment.env.example). Set `FACTORY_RUNTIME` to `codex`
or `claude` and `FACTORY_REPO` to the repository name alone. Set
`FACTORY_GITHUB_OWNER` to the organization or personal login that owns the
repository. Olympus looks up the account type on GitHub before registering
the App. For a personal account, sign in as that user to approve registration
and select only the intended repository.

Set `FACTORY_WORKSPACE` to the absolute path of
the product clone and `FACTORY_CREDENTIALS_DIR` to the absolute path of
`$private/credentials`. Enter literal paths and the Slack workspace ID.
Keep each token in a separate mode-600 file outside all sandbox mounts.

Guided enrollment initializes the team and mounts one writable product
checkout per agent. Olympus checks that its Git origin matches the configured
repository. Granting the GitHub App access to more repositories does not
clone them or add workspaces.

```sh
olympus agent provision builder --team ../example-team --env-file "$private/enrollment.env"
```

Follow the approval and credential instructions printed by the CLI. After you
install the GitHub App on the selected repo, install the Slack App, and invite
its bot to the intended channel, fill in the channel and token file paths.
Rerun the same command to continue. The CLI reuses saved registrations, checks
credentials and channel access, and records the agent only after sandbox
verification. The coding agent uses its own runtime login. Configure that login
for the selected runtime when preparing the sandbox host.

The CLI writes `sbxenv.yaml` to `<credentials-dir>/<engineer>-sandbox/` for
review. Each creation attempt uses a separate owner-only file in that same
directory. Keep the attempt file while its sandbox exists. If creation fails,
check the sandbox inventory before clearing the attempt file. The template
declares the selected runtime, product checkout, read-only team and factory
mounts, and the two kits. The CLI
applies GitHub and Slack bindings separately on the host. You can inspect the
generated template with `sbx env plan /private/path/sbxenv.yaml`. See Docker's
[sandbox environment file reference](https://docs.docker.com/ai/sandboxes/configuration/environment-files/).

```sh
olympus agent list --team ../example-team
olympus agent verify builder --team ../example-team --ready
olympus agent run builder --team ../example-team
```

In another terminal, [watch your first agent](observatory/README.md#watch-your-first-agent).

## Prepare and check a sandbox

For a new sandbox, `agent provision` and `agent enroll --apply` run preparation
after recording the verified enrollment. The CLI reports a failure if the
sandbox cannot start work. Adoption only records the existing identity.
Use these commands on a running sandbox with both kits and the read-only
team and factory mounts.

```sh
olympus agent prepare builder --team ../example-team
olympus agent verify builder --team ../example-team --ready
```

Run `prepare` after a sandbox restart or if setup stopped after enrollment.
It checks the pinned sandbox ID, GitHub App, repository and Slack identity
before writing anything inside the sandbox. It preserves unrelated user
instructions. Open a fresh Codex or Claude session to load the team context
and role. Place the member's profile in `team/builder/README.md`,
`team/builder/soul.md` and `team/builder/portrait.png` in the team checkout.
The profile files are optional and stay outside the product checkout.

Set `FACTORY_ROLE=writer` or pass `--role writer` for a Hugo blog. On Linux
amd64 and arm64 the host downloads missing tools and checks pinned digests
before installation in the sandbox user's home. This role checks Hugo Extended
0.169.0, Node.js 20 or later and the six [blog skills](https://github.com/mdelapenya/blog-skills).
The installer supplies the Node executable only. Keep an existing compatible
runtime or resolve conflicting files before retrying. Provide the site's
ignored `blog-config.md` in the checkout following the skills' example.
The operator still owns publishing decisions.

One receiver in the sandbox monitors Slack mentions in the configured channel
and scans the enrolled repository for the member's PRs and review assignments
every five minutes. Enable Slack Socket Mode, subscribe to `app_mention`, and
invite the bot to the channel. Do not start a second listener for the same app.
The receiver saves mention references and PR notices under
`~/.local/state/olympus/inbox/` in the sandbox. Sessions check the inbox on
startup. Delivery does not launch a model turn, send replies or authorize work.

Plain `agent verify` checks the enrolled identities. Add `--ready` to also
check startup instructions, role tools and receiver health without installing
or starting them. These checks do not prove that the provider can complete
a model request or that Slack event subscriptions are configured correctly.

## Run enrollment steps individually

Run these commands from the factory checkout on the sandbox host. Use a
separate team Git repository and a dedicated clone of the product repository
for each engineer. Configure the chosen agent runtime's login in Docker
Sandboxes. GitHub and Slack bindings cover repository and channel access.
See [Federation](FEDERATION.md) for what belongs in the team repository.

```sh
olympus doctor
git init ../example-team
olympus init ../example-team --github-org example-org \
  --slack-workspace TEXAMPLE --slack-channel CEXAMPLE
olympus agent enroll builder --team ../example-team \
  --repo example-service --workspace ../example-service-builder
```

For a personal account, use `--github-user your-login` in place of `--github-org example-org`.
`init` writes `factory.json` and preserves an existing upstream pin. Use the
workspace and channel IDs from Slack, including for private channels. The
channel is the first place the bot needs to read. Invite the bot to it
after installing the app.

`agent enroll` prints a plan. The two provisioning commands create the app registrations.
Run them on the host from which you will enroll the engineer.

```sh
mkdir -p -m 700 "$HOME/.local/share/software-factory"
olympus agent provision github builder --team ../example-team \
  --repo example-service --workspace ../example-service-builder \
  --credentials-dir "$HOME/.local/share/software-factory"
olympus agent provision slack builder --team ../example-team \
  --repo example-service --workspace ../example-service-builder \
  --credentials-dir "$HOME/.local/share/software-factory" \
  --config-token-file /private/path/workspace-config.token
```

For GitHub, open the loopback link in a browser on the same host, then approve
registration. The CLI exchanges the callback code and saves the App PEM to the
private credential directory. Open the installation link it prints, choose
**Only select repositories**, and install on the intended product repo.
Enrollment discovers that installation from the App's credentials.
GitHub generates the App authentication key during registration. To create a
GitHub-verified bot commit, use an authenticated App API operation that lets
GitHub set the author, committer, and signature.
[GitHub App manifest registration](https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest)
and [bot verification](https://docs.github.com/en/authentication/managing-commit-signature-verification/about-commit-signature-verification).

For Slack, generate a configuration token for the selected workspace and place
it in a mode-600 file. The CLI calls the Manifest API and prints the app settings
link. Approve installation, invite the bot to the chosen channel, and generate
an App-Level Token with `connections:write`. Save the bot and app tokens to
separate mode-600 files and record the bot user ID (the `user_id` returned by
Slack's `auth.test`). Keep configuration tokens on the operator host.

If Slack registration stops with `NAME-apps/slack.pending.json` in the credential
directory, check the selected workspace's app list before retrying. Use the App
ID from the CLI or the pending file when available. If you confirm the app
exists, save its `appId`, `workspace`, and `repository` as JSON in owner-only
`NAME-apps/slack.json`, then remove the pending file. If you confirm no app
was created, remove the pending file and rerun provisioning.
An interrupted command may leave `NAME-apps/slack.lock`. Confirm that no
process is using this registration before removing a stale lock. Keep
`slack.pending.json` in place while reconciling the registration.
[Slack Manifest API](https://docs.slack.dev/reference/methods/apps.manifest.create/)
and [Socket Mode setup](https://docs.slack.dev/apis/events-api/using-socket-mode/).

```sh
chmod 600 /private/path/builder-app.token /private/path/builder-bot.token
olympus agent enroll builder --team ../example-team \
  --repo example-service --workspace ../example-service-builder --apply \
  --credentials-dir "$HOME/.local/share/software-factory" \
  --slack-app-token-file /private/path/builder-app.token \
  --slack-bot-token-file /private/path/builder-bot.token --slack-bot-user UEXAMPLE
```

By default the CLI uses the `engineer` role, the `codex` runtime and the
`<owner>-<handle>` GitHub App slug. Set `--role`, `--runtime claude`
or `--github-app` in both commands when you want different values. The CLI
uses the standard engineer permission profile for all roles. Use the manual
procedure below for a custom grant profile, such as a read-only reviewer.

The CLI checks the GitHub installation, Slack workspace, bot, channel access
and Socket Mode credentials. It creates a named sandbox with a writable
product checkout and read-only factory and team mounts. It binds the credentials
on the host, verifies GitHub and Slack again from inside the sandbox and writes
`team/agents.json` only after those checks pass. Review and commit the metadata
in the team repository.

```sh
olympus agent verify builder --team ../example-team --ready
olympus agent list --team ../example-team --format tsv > /private/path/review-roster.tsv
olympus agent run builder --team ../example-team
```

`verify` checks the enrolled sandbox and its effective identities. `agent list --format tsv`
outputs the member-to-App mapping used by the [PR watcher](scripts/pr-watch.md).
The native doctor checks Git, sandbox inventory and sandbox command availability.
Olympus searches for
the factory checkout above its executable and then above the working directory.
Set `OLYMPUS_FACTORY_ROOT` to the factory checkout when running an installed
binary from elsewhere. Use a team checkout and parent directories you trust. Olympus
opens the agent inventory relative to the verified checkout and rejects
symlinked inventory directories and files.
Native verification uses `sh`, `curl` and `jq` inside the existing sandbox
to check the scoped Slack bindings. It reports missing `curl` or `jq`
separately from failed Slack verification.

Use `olympus agent enroll NAME --team TEAM --repo REPO --workspace CHECKOUT`
to generate the registration links and Slack manifest. Add the same
`--apply` options shown above to enroll with Olympus. Apply copies the
host executable into the private credential directory so credential refresh
can use a stable path independently of where you installed Olympus. The
enrollment checks use the sandbox's shell tools, including Git, `curl` and
`jq`.

The kit exposes the pinned team instructions through `olympus-agent team context`.
Before running `agent enroll --apply` or creating an environment from a generated
template, prepare the team kit for the sandbox architecture. See the [team kit
build instructions](kits/team-context/README.md#prepare-the-kit).
Record who can authorize work in the team norms and choose a receiving session
for each app before arming the PR watch or Slack listener.

If provisioning stops after sandbox creation, rerun the same `--apply`
command with the same credential directory. The private enrollment journal
checks the configuration and sandbox ID before continuing. If the sandbox was
replaced or creation finished before its ID was recorded, inspect it with
`sbx inspect` and reconcile it before continuing. For an interrupted provider
installation, inspect the private enrollment directory before retrying.
Keep the journal, PEM and Slack token files outside all mounted checkouts.
Olympus checks filesystem identity for credential paths and their ancestors,
including alternate capitalization on case-insensitive volumes.

For ongoing operation, run `verify` after credential rotation or policy
changes. Use the [revocation procedure](SECURITY.md) for offboarding and
remove the corresponding record from `team/agents.json` after access is revoked.

## Manual enrollment

### 1. Register a GitHub App

Generate a permission profile to use when creating the app in your GitHub
account settings.

```sh
olympus manifest github example-factory-builder https://example.com/factory
```

In the owner’s **Settings → Developer settings → GitHub Apps**, create a
private App for the agent, disable webhooks, and set the repository permissions
shown by the command. If the role only reviews, use Contents read and retain
only the permissions it needs. Keep your provider configuration consistent with
the grants you want minted. Repositories, account permissions and
administration are managed by the operator.

Install the App on **Only select repositories** and choose the agent's
repositories. Record the App ID, installation ID and actual App slug. You can
see the installation ID in the installation settings URL. Generate a private
key in the App settings. Store it outside all checkouts and sandbox mounts.

Make a private copy of [the provider example](github/examples/provider.json)
and replace its values. Set `organization` to the installation owner and list
only the repository names, without owner prefixes. The provider verifies the
App and selected installation, requests a short-lived token with the listed
permissions and checks its repository list. For a personal installation, also set
`"personal": true` in the provider JSON and use the login for `organization`.

```sh
mkdir -p -m 700 "$HOME/.local/share/software-factory"
chmod 600 /private/path/builder.json /private/path/builder.pem
olympus github install-provider /private/path/builder.json /private/path/builder.pem \
  "$HOME/.local/share/software-factory/example-builder"
```

The installer prints the resolver path. Its standard output is used by
`sbx` for authentication and contains a credential when invoked. Keep the
resolver and everything it reads outside any sandbox mount, including
indirect mounts through a shared parent directory.

See [registering GitHub Apps](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/registering-a-github-app)
and [scoping installation tokens](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-an-installation-access-token-for-a-github-app).

### 2. Register a Slack App

```sh
olympus manifest slack example-builder
```

Paste the generated JSON into [Slack's Create from a manifest flow](https://api.slack.com/apps).
Install it in your workspace and invite its bot only to the channels it needs.
Record its workspace and user IDs using `auth.test` from your approved Slack
client. Create an App-Level Token with `connections:write` in the App settings.
Keep the bot token and app token in separate mode-600 files outside the
workspace. For a host-run listener you can instead store them together in a
private copy of [the environment template](slack/examples/tokens.env).

The bot token can read channel history and send messages where it is authorized.
The app token opens the Socket Mode connection. If your workspace requires
rotation, manage rotation with your credential system before using the listener.

See [Slack Socket Mode setup](https://docs.slack.dev/apis/events-api/using-socket-mode/).

### 3. Create and bind a Docker Sandbox

Create a sandbox from this repository's directory. Replace the example
workspace with a dedicated clone of the agent's product repository.

On a clean host with Go installed, prime the cache from the module root
while your configured Go module proxy is reachable.

```sh
GOTOOLCHAIN=go1.27.5 GOFLAGS=-buildvcs=false GOPROXY=https://proxy.golang.org go mod download
```

Substitute your Go module proxy URL if you use a mirror. This downloads
the pinned host toolchain and module dependencies for offline kit
preparation. The same cache works for both Linux sandbox architectures.
Select `amd64` or `arm64` to match the sandbox.

```sh
sh scripts/prepare-agent-kits.sh amd64 # use arm64 for an arm64 sandbox
sbx create --name example-builder codex /path/to/agent-workspace \
  --kit ./kits/team-context --kit ./kits/slack-socket-mode
sbx inspect example-builder
```

Inspect the mounts, including aliases, before binding credentials. Verify the
provider directory and token files are missing or inaccessible inside the
sandbox. Allow GitHub traffic for the exact hosts required by Git and `gh` if
your sandbox policy requires an explicit allow rule.

```sh
sbx policy allow network --sandbox example-builder github.com,api.github.com
./scripts/bind-github.sh example-builder \
  "$HOME/.local/share/software-factory/example-builder/provider" \
  example-factory-builder example-org/example-service
olympus sandbox bind-slack example-builder /private/path/slack-app.token /private/path/slack-bot.token
sbx run --name example-builder
```

The binder verifies that the scoped App is the effective GitHub identity.
If the identity check fails, pause GitHub writes and inspect the sandbox and
the host's secret bindings. Add no global factory credential.

Only for a manually managed sandbox without an active receiver, verify Slack by running the [listener](kits/slack-socket-mode/README.md) inside
the sandbox, then mention the bot in a channel it has joined. Compare the
bot's identity with the app installed in Slack before posting. The same
listener can be run on the host instead:

```sh
set -a; . /private/path/slack.env; set +a # Only source a trusted shell-compatible file.
olympus slack listen 300 CEXAMPLE
```

To send a handoff as the enrolled bot, run the post tool from the sandbox with
its scoped credential, or from the host with the private Slack environment
file. Supply the returned Slack timestamp as the optional second argument to
reply in the same thread.

Inside a sandbox with the team kit:

```sh
/usr/share/sandbox/kit/team-context/olympus-agent slack post CEXAMPLE < handoff.txt
```

On the host with a native `olympus-agent` on your PATH:

```sh
set -a; . /private/path/slack.env; set +a # Only source a trusted shell-compatible file.
olympus-agent slack post CEXAMPLE < handoff.txt
```

See [Docker Sandboxes credential management](https://docs.docker.com/ai/sandboxes/configuration/credentials/)
for supported bindings and refresh behavior. Kit and custom secret features
depend on the installed Sandbox version.

See [GitHub](github/manifests/example.json) and
[Slack](slack/manifests/example.json) for example manifests.

## Enroll a running sandbox or a host checkout

Start with a separate team Git repository. From the Olympus checkout, configure
the team using your GitHub owner and Slack workspace and channel IDs.
You can omit `--team` only when running from the team repository root.

```sh
olympus init ../example-team --github-org example-org \
  --slack-workspace TEXAMPLE --slack-channel CEXAMPLE
olympus agent discover --team ../example-team
```

### Sandbox prerequisites

Discovery identifies candidate targets. A running sandbox can appear in
discovery even if it cannot pass enrollment. Check these requirements before
adopting it.

- **Host and runtime.** Sign in to Docker Sandboxes. Use `sbx ls --json` to
  confirm the exact name, ID and running state. Select the sandbox's runtime
  with `--runtime codex` or `--runtime claude`.
- **Guest tools.** Prepare the [Olympus team kit](kits/team-context/README.md#prepare-the-kit)
  for the guest architecture and include it when creating the sandbox.
  The workload needs Git, `sh`, `curl` and `jq`. The kit supplies `gh` and
  the required `whoami.sh` probe at the path shown below.
- **GitHub.** The sandbox's effective GitHub App must have access to the
  intended repository in the configured organization. Olympus can infer the
  repository only when the installation grants exactly one. For multiple
  grants, explicitly record the chosen `owner/repo` in the agent's
  `repository` field in `team/agents.json` before previewing.
- **Slack.** Bind one sandbox-scoped placeholder each for `SLACK_BOT_TOKEN`
  and `SLACK_APP_TOKEN`. The bot must belong to the configured workspace
  and be able to read the selected channel's history. The app token must
  support Socket Mode. See [Slack setup](#2-register-a-slack-app) and
  [credential binding](#3-create-and-bind-a-docker-sandbox).

Run these checks from the host. Substitute the sandbox name, expected App
slug (without `[bot]`) and repository. The helper checks the installation
and bot identity. The last command checks access to the specific repository.

```sh
sbx exec worker-c -- sh -ec '
  for tool in git gh curl jq; do command -v "$tool" || exit 1; done
  sh /usr/share/sandbox/kit/team-context/scripts/whoami.sh example-org-builder
'
sbx exec worker-c -- gh api repos/example-org/example-service --silent
```

If a check fails, correct the missing tool, kit or binding separately.
Adoption never installs helpers, provisions credentials or restarts a sandbox.

### Preview and apply

Preview may query installed identities. Stop after preview for a read-only
check. Apply verifies the pinned target, GitHub access, Slack bot identity,
channel access and Socket Mode before writing the enrollment.

```sh
olympus agent enroll builder --team ../example-team --sandbox worker-c --runtime codex
```

Compare the displayed sandbox ID with `sbx ls --json`. Check the repository,
runtime and role. If the ID matches, copy the printed apply command or
substitute that ID for `DISPLAYED_ID` below. If the ID changes, stop and
verify the target again.

```sh
olympus agent enroll builder --team ../example-team --sandbox worker-c \
  --sandbox-id DISPLAYED_ID --runtime codex --apply
olympus agent inspect builder --team ../example-team
olympus agent status --team ../example-team
```

### Host checkout

Preview with an absolute path to the checkout you want to observe.

```sh
olympus agent enroll observer --team ../example-team --host --workspace /absolute/canonical/checkout
```

Review the path before repeating the command with `--apply`. Host enrollment
records the checkout without launching a runtime. Host verification and
execution are unavailable. To authorize observation, include the same
`host` path in your [private mapping](observatory/README.md#choose-private-preferences).
