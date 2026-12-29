package slackpost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/slackwire"
)

type directory struct {
	Workspace, Channel, Member string
	Users                      map[string]string
}

var slackUser = regexp.MustCompile(`^[UW][A-Z0-9]+$`)
var reviewNumber = regexp.MustCompile(`^review ([1-9][0-9]*)$`)

// Use the trusted team mount or an operator-provided address book for
// adopted sandboxes. Never resolve a recipient from the product checkout.
func contacts() directory {
	home, err := os.UserHomeDir()
	if err != nil {
		return directory{}
	}
	path := filepath.Join(home, ".local", "state", "olympus", "ping.json")
	if info, err := os.Lstat(path); !os.IsNotExist(err) {
		var d directory
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return directory{}
		}
		b, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(b, &d) != nil {
			return directory{}
		}
		return d
	}
	const root = "/workspace/factory-team/"
	var cfg struct {
		Team struct{ SlackWorkspaceID, SlackChannelID string }
	}
	var roster map[string]struct{ SlackBotUser string }
	meta, err := os.ReadFile(root + "factory.json")
	if err != nil || json.Unmarshal(meta, &cfg) != nil {
		return directory{}
	}
	rows, err := os.ReadFile(root + "team/agents.json")
	if err != nil || json.Unmarshal(rows, &roster) != nil {
		return directory{}
	}
	d := directory{cfg.Team.SlackWorkspaceID, cfg.Team.SlackChannelID, os.Getenv("FACTORY_MEMBER"), map[string]string{}}
	for handle, row := range roster {
		d.Users[handle] = row.SlackBotUser
	}
	return d
}

func Ping(ctx context.Context, args []string, out, diag io.Writer, d Dependencies) int {
	preview := len(args) > 0 && args[0] == "--dry-run"
	if preview {
		args = args[1:]
	}
	if len(args) < 2 {
		fmt.Fprintln(diag, "Usage: ping [--dry-run] HANDLE[,HANDLE...] MESSAGE. Try ping reader review 42")
		return 2
	}
	team := contacts()
	self := team.Users[team.Member]
	if !slackwire.ValidChannel(team.Channel) || team.Workspace == "" || !slackUser.MatchString(self) {
		fmt.Fprintln(diag, "Check the team directory and sender.")
		return 2
	}
	var recipients []string
	seen := map[string]bool{self: true}
	for _, name := range strings.Split(args[0], ",") {
		handle := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "@"))
		target := team.Users[handle]
		if handle == "" || !slackUser.MatchString(target) || seen[target] {
			fmt.Fprintln(diag, "Choose distinct enrolled coworkers other than yourself.")
			return 2
		}
		seen[target] = true
		recipients = append(recipients, "<@"+target+">")
	}
	message := strings.TrimSpace(strings.Join(args[1:], " "))
	if message == "" || strings.ContainsAny(message, "<>") || strings.Contains(message, "[olympus:") || strings.HasPrefix(message, "to:") || strings.HasPrefix(message, "@") {
		fmt.Fprintln(diag, "Supply just the message. Olympus adds the mentions.")
		return 2
	}
	message = reviewNumber.ReplaceAllString(message, "Please review #$1")
	text := strings.Join(recipients, " ") + " " + message
	if preview {
		fmt.Fprintln(out, text)
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", "https://slack.com/api/auth.test", nil)
	req.Header.Set("Authorization", "Bearer "+d.Token)
	if d.Token == "" || !team.authenticated(req, d.Client, self) {
		fmt.Fprintln(diag, "No message sent. Verify the enrolled Slack identity and workspace.")
		return 1
	}
	return post(ctx, []string{team.Channel}, strings.NewReader(text), out, diag, d, true)
}

func (t directory) authenticated(req *http.Request, c *http.Client, self string) bool {
	res, err := slackwire.Client(c).Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	var auth struct {
		OK   bool
		Team string `json:"team_id"`
		User string `json:"user_id"`
	}
	raw, err := slackwire.ReadResponse(res.Body, 1<<20)
	return err == nil && res.StatusCode == 200 && json.Unmarshal(raw, &auth) == nil && auth.OK && auth.Team == t.Workspace && auth.User == self
}
