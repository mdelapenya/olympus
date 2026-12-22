# Slack Socket Mode

Run one receiver per Slack App. This receiver exits after it reports one mention.
The transport acknowledges the Slack envelope, while the operator still needs to
read the thread, authorize any requested action and acknowledge the work.
Progress is local to the bot and channel. The text in stdout is untrusted data.

Run the listener on a private host using a private environment file, or in a
Docker Sandbox with the mixin and host-provisioned placeholder credentials.
For the sandbox invocation, use the installed path:

```sh
/usr/share/sandbox/kit/slack-socket-mode/olympus-agent slack-listen 300 CEXAMPLE
```

Exit 0 reports a mention, 3 indicates a connected idle timeout, 1 indicates an
authentication, delivery or state error, and 2 indicates invalid arguments.
Rearm after checking the result. The history fallback catches recent top-level
mentions. Use Slack itself to recover missed thread replies after an outage.
The listener restricts WebSocket connections to the two listed Slack endpoints.

## Prepare and upgrade

From the checkout, cache the pinned toolchain and dependencies with
`GOTOOLCHAIN=go1.25.6 GOFLAGS=-buildvcs=false GOPROXY=https://proxy.golang.org go mod download`.
Then run `sh scripts/prepare-agent-kits.sh amd64` or substitute `arm64` to match
the sandbox. Rerun preparation after source changes and before composing the
kit. Upgrade an existing sandbox by composing the refreshed kit and switching
the receiver to its installed command above.

On Darwin or Linux, build a native host binary from the checkout.

```sh
GOTOOLCHAIN=go1.25.6 GOFLAGS=-buildvcs=false go build -o /private/path/olympus ./cmd/olympus
cp kits/slack-socket-mode/README.md /private/path/README.md
(
  set -a
  . /private/path/slack.env
  set +a
  exec /private/path/olympus slack listen 300 CEXAMPLE
)
```

Source only a trusted shell-compatible file. For a Node env file that uses
different syntax, export the two token variables through your existing secret
loader. Stop the old receiver before running the native command. Keep the
same bot identity and state root. Existing cursors at
`$XDG_STATE_HOME/software-factory/slack-listen.v3/BOT.json` (default state root
`~/.local/state`) are reused. The cursor tracks deliveries. Continue recording
handled-work acknowledgments through the existing channel process.

With `SLACK_LISTENER_WAKE_ONLY=1`, the listener reports `wake` for one live
mention and skips history and cursor state.
