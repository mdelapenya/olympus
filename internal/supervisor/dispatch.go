package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
)

// Assignment is a private operator grant for exactly one existing request.
// The worker chooses among enrolled reviewers. Slack cannot change the grant.
type Assignment struct {
	Team, TeamRoot, Repo, Handle, Guest, SandboxID, Runtime, Login, Bot string
	Workspace, Channel, Sender, Thread                                  string
	Issue                                                               int
	Requester                                                           string
	RequesterID                                                         int64
	Base, Head, Document, Digest                                        string
	Context                                                             []string
	Reviewers                                                           map[string]Candidate
}
type Candidate struct{ Login, Bot string }
type DispatchState struct {
	ID, Phase, Head, Reviewer, Acceptance, Request, Digest string
	PR                                                     int
	Updated                                                time.Time
}
type dispatchCall struct {
	Grant      Assignment
	State      DispatchState
	Action     string
	RetryAfter string
}

func (a Assignment) policy() Policy {
	return Policy{Team: a.Team, TeamRoot: a.TeamRoot, Repo: a.Repo, Handle: a.Handle, Guest: a.Guest, SandboxID: a.SandboxID, Runtime: a.Runtime, Reviewer: a.Login, Bot: a.Bot, Sender: a.Sender, Workspace: a.Workspace, Channel: a.Channel}
}
func (a Assignment) id() string {
	return key(a.Workspace, a.Channel, a.Thread, a.Repo, a.Issue, a.Handle)
}
func safeDocPath(p string) bool {
	if len(p) > 256 || !strings.HasSuffix(p, ".md") || !strings.HasPrefix(p, "docs/") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if !name.MatchString(part) {
			return false
		}
	}
	return true
}
func (a Assignment) valid() bool {
	owner, repo, _ := strings.Cut(a.Repo, "/")
	for _, v := range []string{owner, repo, a.Team, a.Handle, a.Guest, a.SandboxID, a.Bot, a.Workspace, a.Channel, a.Sender, a.Base} {
		if !name.MatchString(v) {
			return false
		}
	}
	if !filepath.IsAbs(a.TeamRoot) || !login.MatchString(a.Login) || !login.MatchString(a.Requester) || a.Bot == a.Sender || !stamp.MatchString(a.Thread) || a.Issue <= 0 || a.RequesterID <= 0 || !sha.MatchString(a.Head) || !safeDocPath(a.Document) || len(a.Reviewers) == 0 || len(a.Context) > 16 || (a.Runtime != "claude" && a.Runtime != "codex") {
		return false
	}
	for _, p := range a.Context {
		for _, part := range strings.Split(p, "/") {
			if !name.MatchString(part) {
				return false
			}
		}
	}
	for handle, r := range a.Reviewers {
		if !name.MatchString(handle) || !login.MatchString(r.Login) || !name.MatchString(r.Bot) || strings.EqualFold(handle, a.Handle) || strings.EqualFold(strings.TrimSuffix(a.Login, "[bot]"), strings.TrimSuffix(r.Login, "[bot]")) || r.Bot == a.Bot {
			return false
		}
	}
	return true
}
func (a Assignment) ready(ctx context.Context) error {
	if err := a.policy().ready(ctx); err != nil {
		return err
	}
	var roster map[string]struct{ GitHubApp, SlackBotUser, Repository, Role string }
	raw, err := os.ReadFile(filepath.Join(a.TeamRoot, "team", "agents.json"))
	if err != nil || json.Unmarshal(raw, &roster) != nil {
		return offline
	}
	for h, c := range a.Reviewers {
		r := roster[h]
		if r.Role != "engineer" || r.Repository != a.Repo || r.GitHubApp != strings.TrimSuffix(c.Login, "[bot]") || r.SlackBotUser != c.Bot {
			return offline
		}
	}
	return nil
}

func dispatch(ctx context.Context, dir string, out io.Writer, inspect bool) error {
	var a Assignment
	b, err := os.ReadFile(filepath.Join(dir, "assignment.json"))
	if err != nil || json.Unmarshal(b, &a) != nil || !a.valid() {
		return invalid
	}
	if err = a.ready(ctx); err != nil {
		return err
	}
	lock, err := publisherLock(a.Workspace, a.Bot)
	if err != nil {
		return err
	}
	defer lock.Close()
	grant := key(a)
	path := filepath.Join(dir, "dispatch.json")
	state := DispatchState{ID: a.id(), Phase: "queued"}
	if raw, err := os.ReadFile(path); !os.IsNotExist(err) {
		var saved struct {
			Grant string
			State DispatchState
		}
		if err != nil || json.Unmarshal(raw, &saved) != nil || saved.Grant != grant || saved.State.ID != state.ID {
			return invalid
		}
		state = saved.State
	}
	save := func() error {
		state.Updated = time.Now().UTC()
		return privatejson.WriteDurable(path, struct {
			Grant string
			State DispatchState
		}{grant, state}, 0600)
	}
	retryAfter := ""
	if raw, err := os.ReadFile(filepath.Join(dir, "retry.json")); err == nil {
		var decision struct {
			Execution, RetryAfter                           string
			PreviousProcessExited, NoResult, BudgetApproved bool
		}
		if json.Unmarshal(raw, &decision) != nil || decision.Execution != state.ID || !decision.PreviousProcessExited || !decision.NoResult || !decision.BudgetApproved || !name.MatchString(decision.RetryAfter) {
			return invalid
		}
		retryAfter = decision.RetryAfter
	}
	call := func(action string) (DispatchState, error) {
		work, cancel := context.WithTimeout(ctx, 6*time.Minute)
		defer cancel()
		cmd := process(work, filepath.Join(dir, "connect-author"), a.Guest)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
		raw, _ := json.Marshal(dispatchCall{a, state, action, retryAfter})
		cmd.Stdin = strings.NewReader(string(raw))
		var reply DispatchState
		var output capped
		cmd.Stdout = &output
		if cmd.Run() != nil || json.Unmarshal(output.Bytes(), &reply) != nil || reply.ID != state.ID {
			return reply, fmt.Errorf("%s: check authenticated bridge and guest diagnostics", action)
		}
		return reply, nil
	}
	if inspect {
		reply, err := call("inspect")
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(reply)
	}
	if a.Digest == "" {
		return invalid
	}
	graph := beads{filepath.Join(dir, "tasks"), a.Handle}
	job := Job{Execution: a.id(), Bead: "review-" + a.id(), Generation: 1, Pull: Pull{Head: a.Head}}
	for state.Phase != "requested" {
		for _, file := range []string{"paused", "pause-author", "drain"} {
			if _, err := os.Lstat(filepath.Join(dir, file)); !os.IsNotExist(err) {
				return changed
			}
		}
		if err := a.ready(ctx); err != nil {
			return err
		}
		if state.Phase == "queued" {
			verified, err := call("inspect")
			if err != nil {
				return err
			}
			if verified.Digest != a.Digest {
				return changed
			}
			if err := save(); err != nil {
				return err
			}
			if err := graph.claim(ctx, job); err != nil {
				return err
			}
			state.Phase = "claimed"
			if err := save(); err != nil {
				return err
			}
		}
		next := map[string]string{"claimed": "checked", "checked": "pushed", "pushed": "opened", "opened": "requested"}[state.Phase]
		if next == "" {
			return invalid
		}
		if retryAfter != "" && state.Phase == "claimed" {
			if row, err := graph.lookup(ctx, job); err != nil || row.Status != "in_progress" {
				return ownership
			}
			if err := graph.run(ctx, nil, "heartbeat", job.Bead); err != nil {
				return err
			}
		}
		if err := graph.verify(ctx, job); err != nil {
			return err
		}
		updated, err := call(state.Phase)
		if err != nil {
			return err
		}
		if updated.Phase != next || !sha.MatchString(updated.Head) || !stamp.MatchString(updated.Acceptance) || a.Reviewers[updated.Reviewer].Login == "" || state.Reviewer != "" && (state.Reviewer != updated.Reviewer || state.Head != updated.Head) || (next == "opened" || next == "requested") && updated.PR <= 0 || next == "requested" && !stamp.MatchString(updated.Request) {
			return errors.New("invalid author evidence")
		}
		state = updated
		if err := save(); err != nil {
			return err
		}
		if state.Phase == "requested" {
			break
		}
		if err = json.NewEncoder(out).Encode(state); err != nil {
			return err
		}
	}
	if err := graph.close(ctx, job, a.policy().url(state.PR)+" "+state.Head+" review requested"); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(state)
}
