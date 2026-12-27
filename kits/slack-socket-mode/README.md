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

## Prepare the kit

From the checkout, cache the pinned toolchain and dependencies with
`GOTOOLCHAIN=go1.25.6 GOFLAGS=-buildvcs=false GOPROXY=https://proxy.golang.org go mod download`.
Then run `sh scripts/prepare-agent-kits.sh amd64` or substitute `arm64` to match
the sandbox. Prepare the kit before composing it with the agent workload.

## Run on the host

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

Source only a trusted shell-compatible file. Run one receiver per App.
The listener tracks deliveries in
`$XDG_STATE_HOME/software-factory/slack-listen.v3/BOT.json` (default state root
`~/.local/state`). Record handled-work acknowledgments separately in the channel.

With `SLACK_LISTENER_WAKE_ONLY=1`, the listener reports `wake` for one live
mention and skips history and cursor state.

## Review delivery

For Slack-first teams, route the original mention reference to the assigned
reviewer session. Only that session can accept after checking its GitHub watch.
A dispatcher receiving the envelope cannot accept on its behalf. On restart
recover the original thread, including acknowledged replies. Follow the
[handoff contract](../../scripts/pr-watch.md#slack-first-handoffs) and
escalate a broken route. Idle timeouts rearm without invoking a model.
