package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

type tasks interface {
	claim(context.Context, Job) error
	verify(context.Context, Job) error
	close(context.Context, Job, string) error
}

// Only unreleased work may acquire a lease. A cached result is evidence
// of execution, never authority to replace a lost claim.
func workerOwnership(ctx context.Context, store tasks, j Job) error {
	switch j.Phase {
	case "running":
		return store.verify(ctx, j)
	case "starting", "waiting":
		return store.claim(ctx, j)
	default:
		return invalid
	}
}

type beads struct{ dir, actor string }

var ownership = errors.New("check Beads server, task owner and lease")

type bead struct {
	Description                    string
	CloseReason                    string `json:"close_reason"`
	ID, Status, Assignee, Revision string
	Lease                          time.Time `json:"lease_expires_at"`
}

func (b beads) run(ctx context.Context, out any, args ...string) error {
	data, err := os.ReadFile(filepath.Join(b.dir, ".beads", "metadata.json"))
	var meta struct {
		Mode string `json:"dolt_mode"`
	}
	if err != nil || json.Unmarshal(data, &meta) != nil || meta.Mode != "server" {
		return ownership
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bd", append(args, "--actor", b.actor, "--json")...)
	cmd.Dir = b.dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "BEADS_DOLT_PASSWORD=" + os.Getenv("BEADS_DOLT_PASSWORD"), "BD_NON_INTERACTIVE=1"}
	raw, err := cmd.Output()
	if err != nil || out != nil && json.Unmarshal(raw, out) != nil {
		return ownership
	}
	return nil
}
func (b beads) claim(ctx context.Context, j Job) error {
	var rows []bead
	if b.run(ctx, &rows, "list", "--all", "--id", j.Bead) != nil {
		return ownership
	}
	if len(rows) == 0 {
		title := "Work " + j.Head
		if j.Head == "" && stamp.MatchString(j.Request) {
			title = "Slack mention " + j.Request + " in thread " + j.Thread
		}
		args := []string{"create", "--id", j.Bead, title, "--description", j.Execution}
		if j.Parent != "" {
			args = append(args, "--deps", "parent-child:"+j.Parent)
		}
		if j.Depends != "" {
			args = append(args, "--deps", j.Depends)
		}
		if b.run(ctx, nil, args...) != nil {
			return ownership
		}
	} else if len(rows) != 1 || rows[0].ID != j.Bead || rows[0].Status != "open" && rows[0].Status != "in_progress" {
		return ownership
	}
	if b.run(ctx, nil, "update", j.Bead, "--claim") != nil {
		return ownership
	}
	if b.run(ctx, nil, "heartbeat", j.Bead) != nil {
		return ownership
	}
	return b.verify(ctx, j)
}
func (b beads) lookup(ctx context.Context, j Job) (bead, error) {
	var rows []bead
	if b.run(ctx, &rows, "show", j.Bead) != nil || len(rows) != 1 || rows[0].ID != j.Bead || rows[0].Assignee != b.actor {
		return bead{}, ownership
	}
	return rows[0], nil
}
func (b beads) verify(ctx context.Context, j Job) error {
	row, err := b.lookup(ctx, j)
	if err != nil || row.Status != "in_progress" || !row.Lease.After(time.Now()) {
		return ownership
	}
	return nil
}
func (b beads) close(ctx context.Context, j Job, reason string) error {
	if j.Phase == "starting" {
		var rows []bead
		if b.run(ctx, &rows, "list", "--all", "--id", j.Bead) != nil {
			return ownership
		}
		if len(rows) == 0 {
			return nil
		} // crash before create
		if len(rows) != 1 || rows[0].ID != j.Bead {
			return ownership
		}
		if rows[0].Status == "open" && rows[0].Assignee == "" {
			if err := b.claim(ctx, j); err != nil {
				return err
			}
		}
	}
	row, err := b.lookup(ctx, j)
	if err != nil {
		return err
	}
	if row.Status == "closed" {
		return nil
	}
	if row.Status != "in_progress" || row.Revision == "" {
		return ownership
	}
	return b.run(ctx, nil, "close", j.Bead, "--if-revision", row.Revision, "--reason", reason)
}
