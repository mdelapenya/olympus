package factory

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Use the prepared agent from the trusted factory, never the product checkout.
// This also upgrades existing guests without replacing a running sandbox.
func (s Service) readinessAutomation(ctx context.Context, sandbox, member, app, repo, channel string, apply bool) error {
	owner, name, ok := strings.Cut(repo, "/")
	if !validSandboxName(sandbox) || !handle.MatchString(member) || !githubName.MatchString(app) || !ok || !githubName.MatchString(owner) || !enrollmentRepo.MatchString(name) || !verifyChannel.MatchString(channel) {
		return errors.New("Invalid sandbox automation identity.")
	}
	if apply {
		if err := s.installAutomation(ctx, sandbox); err != nil {
			return err
		}
	}
	env, err := s.slackEnv(ctx, sandbox)
	if err != nil {
		return err
	}
	mode := "check"
	if apply {
		mode = "start"
	}
	args := append([]string{"exec"}, env...)
	args = append(args, sandbox, "--", "sh", "-c", automationControl, "olympus-automation", mode, member, app, repo, channel)
	out, err := s.runSandbox(ctx, "Cannot run the sandbox receiver. Check the prepared agent architecture, team kit, gh, jq and sha256sum.", args...)
	if err != nil {
		return err
	}
	switch strings.TrimSpace(string(out)) {
	case "ready":
		return nil
	case "slack":
		return errors.New("Slack receiver offline. Check Socket Mode, app permissions and sandbox WebSocket access.")
	case "github":
		return errors.New("GitHub receiver offline. Check repository access and the team PR watcher.")
	case "slack-and-github":
		return errors.New("Both Slack and GitHub receivers are offline.")
	default:
		return errors.New("Sandbox receivers are missing, stale or stopped. Reapply agent readiness.")
	}
}

func (s Service) installAutomation(ctx context.Context, sandbox string) error {
	const missing = "Prepare kits/team-context/olympus-agent for the sandbox architecture with scripts/prepare-agent-kits.sh."
	path := filepath.Join(s.FactoryRoot, "kits", "team-context", "olympus-agent")
	info, err := os.Lstat(path)
	if s.FactoryRoot == "" || err != nil || !info.Mode().IsRegular() || info.Mode()&0111 == 0 || info.Size() < 1 || info.Size() > 128<<20 {
		return errors.New(missing)
	}
	f, err := os.Open(path)
	if err != nil {
		return errors.New(missing)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return errors.New(missing)
	}
	if _, err := f.Seek(0, 0); err != nil {
		return errors.New(missing)
	}
	args := []string{sandbox, "--", "sh", "-c", automationInstall, "olympus-install", fmt.Sprintf("%x", h.Sum(nil))}
	out, err := s.runSandbox(ctx, "Cannot inspect sandbox receiver installation.", append([]string{"exec"}, args...)...)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(out)) == "installed" {
		return nil
	}
	opts := ExecOptions{Stdin: f, Failure: "Cannot install sandbox receiver. Check the prepared kit and sandbox home directory."}
	return s.enrollmentCommand(ctx, opts, append([]string{"exec", "-i"}, append(args, "install")...)...)
}

const automationInstall = `
set -eu
umask 077
test -n "$HOME" && test "$HOME" != /
dir="$HOME/.local/state/olympus"
agent="$dir/olympus-agent"
for entry in "$HOME/.local" "$HOME/.local/state" "$dir" "$agent" "$dir/inbox" "$dir/roster.tsv"; do
 test ! -L "$entry" || exit 1
done
if [ -x "$agent" ] && printf '%s  %s\n' "$1" "$agent" | sha256sum -c - >/dev/null; then
 echo installed
 exit 0
fi
if [ "${2-}" = install ]; then
 mkdir -p "$dir"
 chmod 700 "$dir"
 tmp=$(mktemp "$dir/.agent.XXXXXXXX")
 trap 'rm -f "$tmp"' EXIT
 cat >"$tmp"
 printf '%s  %s\n' "$1" "$tmp" | sha256sum -c - >/dev/null
 chmod 700 "$tmp"
 "$tmp" automation status >/dev/null
 mv -f "$tmp" "$agent"
fi
`

const automationControl = `
set -eu
umask 077
for tool in jq sha256sum gh; do command -v "$tool" >/dev/null; done
test -r /usr/share/sandbox/kit/team-context/scripts/pr-watch.sh
agent="$HOME/.local/state/olympus/olympus-agent"
if [ ! -x "$agent" ]; then echo stopped; exit 0; fi
exec "$agent" automation "$@"
`
