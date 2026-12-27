package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

var offline = errors.New("sandbox stopped or identity changed; check enrollment and resume explicitly")

// Inventory reads never attach to, start or change a sandbox. The transport
// must independently pin the destination, since inventory can change mid-call.
func (p Policy) ready(ctx context.Context) error {
	data, err := os.ReadFile(filepath.Join(p.TeamRoot, "team", "agents.json"))
	var roster map[string]struct{ Sandbox, SandboxID, Repository, Runtime, Role, GitHubApp, SlackBotUser string }
	if err != nil || json.Unmarshal(data, &roster) != nil {
		return offline
	}
	m := roster[p.Handle]
	role := p.Role
	if role == "" {
		role = "engineer"
	}
	if m.Sandbox != p.Guest || m.SandboxID != p.SandboxID || m.Repository != p.Repo || m.Runtime != p.Runtime || m.Role != role || m.GitHubApp != strings.TrimSuffix(p.Reviewer, "[bot]") || m.SlackBotUser != p.Bot {
		return offline
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sbx", "ls", "--json")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	data, err = cmd.Output()
	var rows []struct{ Name, ID, Status string }
	if err != nil || json.Unmarshal(data, &rows) != nil {
		return offline
	}
	count := 0
	for _, row := range rows {
		if row.Name == p.Guest {
			if row.ID != p.SandboxID || row.Status != "running" {
				return offline
			}
			count++
		}
	}
	if count != 1 {
		return offline
	}
	return nil
}
