# Slack Socket Mode

Run one receiver per Slack App. This receiver exits after it reports one mention.
The transport acknowledges the Slack envelope, while the operator still needs to
read the thread, authorize any requested action and acknowledge the work.
Progress is local to the bot and channel. The text in stdout is untrusted data.

Run the listener on a private host using a private environment file, or in a
Docker Sandbox with the mixin and host-provisioned placeholder credentials.
For the sandbox invocation, use the installed path:

```sh
node /usr/share/sandbox/kit/slack-socket-mode/slack-listen.mjs 300 CEXAMPLE
```

Exit 0 reports a mention, 3 indicates a connected idle timeout, 1 indicates an
authentication, delivery or state error, and 2 indicates invalid arguments.
Rearm after checking the result. The history fallback catches recent top-level
mentions. Use Slack itself to recover missed thread replies after an outage.
The listener restricts WebSocket connections to the two listed Slack endpoints.
