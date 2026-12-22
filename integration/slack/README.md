# Slack integration tests

Run from the repository root with Docker, Git and Go 1.26 available.

```sh
sh integration/slack/test.sh
```

The script uses the build helper shipped in
[testcontainers-go-slack v0.1.0](https://github.com/mdelapenya/testcontainers-go-slack/tree/v0.1.0)
to build a local image from a pinned slack-mock commit. The first run needs
network access to download the dependencies. No Slack account, tokens or
sandbox login are required.

The test runs the Olympus post and listen handlers against one disposable
workspace. It checks threaded posts, live Socket Mode mentions, and history
recovery across listener restarts. The emulator advertises a Slack WebSocket
hostname so the listener validates its ticket normally. The test transport
and dialer route both protocols to the mapped Docker port.

The separate module keeps Testcontainers and its Go 1.26 requirement out
of the CLI and agent builds. Only the integration suite sets the
`slackintegration` build tag.
