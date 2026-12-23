# Enroll an agent

Use one GitHub App and one Slack App per agent. A sandbox name can differ
from the agent handle; runtime (`codex` or `claude`) is independent of the target. Pick your
organization, repository, sandbox and bot names before enrolling. The values
below are examples.

## Guided enrollment from the CLI

Start in the Olympus checkout with Git, Go 1.25.6 and a signed-in Docker
Sandboxes installation. Use a lowercase handle such as `builder` consistently
for enrollment, the team profile and the private Observatory mapping.
Replace `example-org/example-service` with a repository you can clone.

```sh
scripts/build-observatory-go.sh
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
or `claude`, `FACTORY_GITHUB_ORG` to the organization and `FACTORY_REPO` to
the repository name alone. Set `FACTORY_WORKSPACE` to the absolute path of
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
olympus agent verify builder --team ../example-team
olympus agent run builder --team ../example-team
```

In another terminal, [watch your first agent](observatory/README.md#watch-your-first-agent).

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
An interrupted command may leave `NAME-apps/slack.lock`. Confirm that no Go
or Node process is using this registration before removing a stale lock. Keep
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
`<organization>-<handle>` GitHub App slug. Set `--role`, `--runtime claude`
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
olympus agent verify builder --team ../example-team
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

Existing sandboxes may still resolve GitHub credentials through an installed
Node provider. Keep its private directory and host Node executable available
until the GitHub binding has been replaced and verified.

- For an interrupted enrollment, rerun the same Olympus `agent enroll --apply`
  command with the original credential directory. Olympus validates the old
  provider and creates a sibling `github-native` directory before rebinding.
- For an enrolled sandbox, use `olympus github install-provider`
  with the existing private configuration and PEM and a new private destination.
  Pass the printed launcher path to `scripts/bind-github.sh` with the sandbox
  name, App slug and repository as shown under manual enrollment. Run
  `olympus agent verify NAME --team TEAM` before retiring the old provider.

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
organization's settings.

```sh
olympus manifest github example-factory-builder https://example.com/factory
```

In **Organization settings → Developer settings → GitHub Apps**, create a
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
permissions and checks its repository list.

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
GOTOOLCHAIN=go1.25.6 GOFLAGS=-buildvcs=false GOPROXY=https://proxy.golang.org go mod download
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

Verify Slack by running the [listener](kits/slack-socket-mode/README.md) inside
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

## Enroll an existing target

`olympus init TEAM` configures a team; profiles alone do not authorize a target.
Discover and inspect before choosing an existing sandbox:

```sh
olympus agent discover --team ../example-team
olympus agent enroll builder --team ../example-team --sandbox worker-c --runtime codex
# Review the displayed ID, then supply that exact ID:
olympus agent enroll builder --team ../example-team --sandbox worker-c --sandbox-id DISPLAYED_ID --runtime codex --apply
olympus agent inspect builder --team ../example-team
olympus agent status --team ../example-team
```

A changed ID requires a fresh review; do not silently adopt a replacement.
Host enrollment requires explicit `--host --workspace PATH`; host execution is
unavailable until a safe attachment is supported. An unmapped host is unavailable
in the observatory; tracked host paths alone never authorize local probes. Discovery, preview and inspection do not provision identities.

### Command compatibility

| Earlier command | Canonical command |
| --- | --- |
| `factory doctor` | `doctor` |
| `factory manifest github/slack ...` | `manifest github/slack ...` |
| `factory provision TEAM NAME --env-file FILE` | `agent provision NAME --team TEAM --env-file FILE` |
| `factory setup TEAM` | `init TEAM` |
| `factory onboard TEAM NAME` | `agent enroll NAME --team TEAM` |
| `factory roster TEAM` | `agent list --team TEAM --format tsv` |
| `factory verify/run TEAM NAME` | `agent verify/run NAME --team TEAM` |
| `factory provision-github/slack TEAM NAME` | `agent provision github/slack NAME --team TEAM` |
| `factory sandbox-template TEAM NAME` | `agent provision env NAME --team TEAM` |
| `factory install-github-provider` | `github install-provider` |
| `factory bind-slack` | `sandbox bind-slack` |

Legacy `factory` aliases remain supported during migration; update callers before
retiring them. No alias removal is scheduled in this change; legacy argument
ordering, streams and exit behavior remain supported. Guest `olympus-agent`
commands retain their vocabulary. Canonical list defaults to human-readable
columns; automation must request `--format tsv`. To roll back a caller, restore its previous alias and preserve the
inventory and pinned IDs. Do not remove credentials or replace a target as a
rollback shortcut.

### Profile-only teams and read-only pilot

Run `olympus init TEAM --github-org ORG --slack-workspace T... --slack-channel C...`
for an existing team with profiles but no configuration. Init preserves the
upstream pin and does not enroll profiles or create targets. Missing targets
remain missing until explicitly selected. Team commands may omit `--team`
only from the validated team root itself; ancestors are never searched.

1. Run `agent discover --team TEAM` and reconcile missing, ambiguous, stopped
   or changed-ID entries. Do not start stopped sandboxes during discovery.
2. Preview with `agent enroll NAME --team TEAM --sandbox EXACT_NAME`; compare
   the displayed immutable ID with `sbx ls --json`. Preview may read installed
   identities; it never creates or repairs bindings.
3. Run `agent inspect NAME --team TEAM` for enrolled records and confirm the
   repository grants, Slack workspace/bot/channel and required tools. Missing
   bindings need separate provisioning or recovery; adoption never provisions.
4. Review the team root, role, runtime and target with the operator. A read-only
   pilot ends before `--apply`, provider installation, listener startup or run.

For an explicitly authorized local checkout, preview
`olympus agent enroll observer --team TEAM --host --workspace /absolute/canonical/checkout`.
Review before repeating with `--apply`. This records authorization without
launching a runtime. Host verify/run remain unavailable. A private Observatory
mapping must explicitly authorize observation; no fallback to host is inferred.

Keep a reviewed copy of inventory and private mapping before applying changes.
For inventory rollback, reconcile the original target ID and restore only the
reviewed record through the normal team review process; do not copy private
credentials into inventory or reuse an ID from a replaced sandbox.
