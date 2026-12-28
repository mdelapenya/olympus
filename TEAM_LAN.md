# Optional T3 access on a private LAN

Olympus can publish an enrolled sandbox's T3 endpoint on a specific macOS
network. Pair a phone through T3's own pairing UI. Olympus never generates,
stores or prints a pairing secret. Use only a trusted LAN. The phone-to-host
leg is plain HTTP and WebSocket traffic. The host-to-guest leg uses SSH.
Subnet and router checks limit exposure but cannot authenticate a phone.
Keep T3 authentication enabled. Do not configure internet port forwarding.

## Prerequisites

Use the [host daemon](SUPERVISION.md#one-daemon-per-host) and a private
0700 root. Install matching host and guest builds. Each member needs a
running sandbox, an enrolled ID, a pinned noninteractive SSH host alias
named after the sandbox with a .sbx suffix, and an executable guest
`~/.local/state/olympus/reviewer/agent`. Disable SSH sandbox auto-creation.
The daemon runs as the operator via launchd at login. It does not start
stopped sandboxes. A sandbox restart, changing DHCP address or a host
restart followed by login requires no manual tunnel setup.

Read the environment ID from a known-good existing T3 connection before
enabling forwarding. Never automatically trust a newly discovered ID.
Create a 0600 file named `lan.json` in the daemon root. This example uses
fictional pins. Use an IPv4 private subnet between /24 and /30.

```json
{
  "Interface": "en0",
  "Subnet": "10.8.4.0/24",
  "Router": "10.8.4.1",
  "MAC": "02:11:0a:33:44:55",
  "Routes": [
    {"Handle":"reader","SandboxID":"guest-id","EnvironmentID":"environment-id","Port":38736}
  ]
}
```

## Install and verify

```sh
olympus lan verify "$root"
olympus lan install "$root"
olympus lan status "$root"
olympus lan endpoints "$root"
```

Verification exercises each route on a temporary port restricted to the
host's own address. Installation repeats verification, then atomically
publishes a private approved snapshot. Editing the draft alone has no
effect. During migration leave any old service running through verification.
After successful installation, unload the old service to release its ports.
Allow a reconciliation cycle, confirm every endpoint with status and retain
the prior configuration for rollback. Never stop another port owner implicitly.

The daemon binds the configured interface address only when the subnet,
router IP and ARP hardware address match. It checks the source subnet and
network before accepting work. A health check before publication and every 15 seconds verifies that
the guest and immutable sandbox ID still match enrollment. Olympus keeps one
foreground SSH session per route and uses yamux to open a separate stream
for each client. Only the health check can start a session. Failed checks
withdraw the route and close the session before a subsequent retry. The
guest agent discovers the T3 port from the guest's server-runtime.json
under ~/.t3/userdata. Only loopback ports 3773 and 38733 are supported.
The guest checks /.well-known/t3/environment on the exact TCP connection
it then relays. Raw bidirectional forwarding supports WebSocket upgrades.
There is no guest TCP listener, detached relay or new sandbox port mapping.

Use the reported HTTP base URL for the corresponding environment on the
phone. Status requires a fresh daemon report and checks the live environment
at each endpoint. If a sandbox goes offline, its route is withdrawn on the
next failed check. The other routes stay active. Check network pins, SSH
host keys, runtime port, identity and port ownership before reinstalling.

## Disable and clean up

```sh
olympus lan remove "$root"
```

Removal revokes the approved snapshot. On reconciliation the daemon
closes listeners and connected clients and removes its status file.
The editable draft and existing T3 pairing records remain. To roll back,
wait for the ports to close and restore the previous service. Olympus
does not remove unrelated loopback port mappings or third-party services.
