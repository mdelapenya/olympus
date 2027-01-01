package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/slackwire"
	"golang.org/x/sys/unix"
)

func Run(ctx context.Context, args []string, out, diag io.Writer) int {
	if len(args) != 2 || !filepath.IsAbs(args[1]) {
		fmt.Fprintln(diag, "usage: olympus team supervise start|inspect|dispatch|verify|status|tasks|logs|pause|resume|pause-author|resume-author|pause-reviewer|resume-reviewer|drain|reconcile-stage|reconcile-select|reconcile-activate|reconcile-delivery-only|reconcile-resolve-launch|reconcile-status|reconcile-report|reconcile-export|reconcile-rollback-check|reconcile-restore-legacy|reconcile-stage-shadow|reconcile-select-shadow /absolute/private/directory")
		return 2
	}
	if err := command(ctx, args[0], args[1], out); err != nil {
		fmt.Fprintln(diag, "supervisor:", err)
		return 1
	}
	return 0
}

var invalid = errors.New("check private directory, policy and journal version")

func command(ctx context.Context, op, dir string, out io.Writer) error {
	if strings.HasPrefix(op, "reconcile-") {
		return runtimeCommand(ctx, op, dir, out)
	}
	return runMember(ctx, op, dir, out, nil)
}
func runMember(ctx context.Context, op, dir string, out io.Writer, feed *subscription) error {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return invalid
	}
	if op != "session-run" && op != "status" && op != "tasks" && op != "logs" && op != "verify" {
		guard, err := cutoverLock(dir, false)
		if err != nil {
			return err
		}
		defer guard.Close()
	}
	if root, selected, err := selectedRoot(dir); err != nil {
		return err
	} else if selected {
		switch op {
		case "status", "tasks", "logs", "verify":
			return inspectRuntime(ctx, "reconcile-status", dir, out)
		case "resume", "resume-author", "resume-reviewer":
			return resumeRuntimeMember(ctx, root, dir, op)
		case "pause", "pause-author", "pause-reviewer", "drain":
			// Emergency controls take the same gate as selected starts.
		default:
			return errSelected
		}
	}
	path := filepath.Join(dir, "journal.json")
	pause := filepath.Join(dir, "paused")
	drain := filepath.Join(dir, "drain")
	exists := func(path string) bool { _, err := os.Lstat(path); return !os.IsNotExist(err) }
	paused := func() bool { return exists(pause) }
	switch op {
	case "pause", "drain", "resume", "pause-author", "pause-reviewer", "resume-author", "resume-reviewer":
		gate, err := authorizationGate(ctx, dir)
		if err != nil {
			return err
		}
		defer gate.Close()
	}
	switch op {
	case "pause":
		return privatejson.WriteDurable(pause, true, 0600)
	case "drain":
		return privatejson.WriteDurable(drain, true, 0600)
	case "resume":
		for _, path := range []string{drain, pause} {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return invalid
			}
		}
		return nil
	case "pause-author", "pause-reviewer":
		return privatejson.WriteDurable(filepath.Join(dir, op), true, 0600)
	case "resume-author", "resume-reviewer":
		if err := os.Remove(filepath.Join(dir, "pause-"+op[7:])); err != nil && !os.IsNotExist(err) {
			return invalid
		}
		return nil
	case "inspect", "dispatch":
		return dispatch(ctx, dir, out, op == "inspect")
	case "verify", "status", "tasks", "logs", "start", "session-run":
	default:
		return invalid
	}
	lock, err := os.Open(dir)
	if err != nil {
		return invalid
	}
	defer lock.Close()
	held := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil
	if held && op == "start" {
		return errors.New("supervisor lock unavailable")
	}
	var cfg Policy
	data, err := os.ReadFile(filepath.Join(dir, "policy.json"))
	if err != nil || json.Unmarshal(data, &cfg) != nil || !cfg.valid() {
		return invalid
	}
	if op == "session-run" {
		return runSession(ctx, dir, cfg)
	}
	state := Journal{Version: 1, Policy: cfg, Jobs: map[int]*Job{}, Receipts: map[string]Receipt{}, Writes: map[string]string{}}
	if data, err = os.ReadFile(path); !os.IsNotExist(err) {
		if err != nil || json.Unmarshal(data, &state) != nil || state.Version != 1 || state.Policy != cfg || state.Jobs == nil || state.Writes == nil || state.Receipts == nil {
			return invalid
		}
		for n, j := range state.Jobs {
			if j == nil || j.Number != n {
				return invalid
			}
		}
	}
	for _, d := range state.Issues {
		if d != nil && d.Phase == legacyHumanPhase {
			d.Phase = "review"
			d.Reason = ""
		}
	}
	if state.Providers == nil {
		state.Providers = retryBook{}
	}
	ctx = withRetries(ctx, state.Providers)
	var incoming <-chan struct{}
	var githubIncoming <-chan struct{}
	if feed != nil {
		if cfg != feed.policy {
			return invalid
		}
		ctx = withSlackGate(ctx, feed)
		state.feed = feed
		incoming = feed.wake
		githubIncoming = feed.githubWake
	}
	for id, plan := range state.Plans {
		if plan == nil || plan.Execution != id || !name.MatchString(id) || plan.Issue <= 0 || cfg.PlanInbox == "" {
			return invalid
		}
	}
	for n, d := range state.Issues {
		if d == nil || n <= 0 || d.Issue != n || d.Authorization <= 0 || d.ID != key(cfg.Team, cfg.Repo, n, d.Authorization) || d.Branch != "olympus/"+d.ID {
			return invalid
		}
	}
	authorPaused := func() bool { return paused() || exists(filepath.Join(dir, "pause-author")) }
	reviewerPaused := func() bool { return paused() || exists(filepath.Join(dir, "pause-reviewer")) }
	if op == "logs" {
		return json.NewEncoder(out).Encode(state.History)
	}
	if op == "status" || op == "tasks" {
		state.refreshReviews(dir)
		var session *SessionStatus
		if g, err := sessionConfig(dir, cfg); err != nil {
			return err
		} else if g != nil {
			st, err := readSession(dir, cfg, *g)
			if err != nil {
				return err
			}
			st.PR = state.linkedPR(*g)
			session = &st
		}
		return json.NewEncoder(out).Encode(struct {
			ThreadSessions               map[string]SessionStatus
			ReviewSessions               map[int]ReviewSession
			Session                      *SessionStatus
			Running, Paused, Draining    bool
			LastScan, NextScan           time.Time
			Owner                        string
			Problem                      string
			Runs                         int
			Jobs, Implementations        map[int]*Job
			Issues                       map[int]*Delivery
			Author                       string
			AuthorPaused, ReviewerPaused bool
			Plans                        map[string]*PlanReview
			Mentions                     map[string]*Mention
			Listener                     bool
			Providers                    retryBook
			Repositories                 map[string]*RepositoryReviews
			Requests                     []RequestStatus
			PendingThreads               int
			MoreHistory                  bool
		}{state.ThreadSessions, state.ReviewSessions, session, held, paused(), exists(drain), state.LastScan, state.NextScan, cfg.Handle, state.Problem, state.Runs, state.Jobs, state.Implementations, state.Issues, cfg.Lifecycle.Writer, authorPaused(), reviewerPaused(), state.Plans, state.Mentions, state.Listener, state.Providers, state.Repositories, state.requests(time.Now()), len(state.Backlog.Threads), state.Backlog.Latest != ""})
	}
	if op == "verify" {
		if _, err := reviewConfig(dir, cfg); err != nil {
			return err
		}
		if _, err := reviewPolicies(dir, cfg); err != nil {
			return err
		}
		if err := cfg.ready(ctx); err != nil {
			return err
		}
		if cfg.Lifecycle.Enabled {
			if err := cfg.writer().ready(ctx); err != nil {
				return err
			}
		}
		return json.NewEncoder(out).Encode(map[string]bool{"inventory": true, "workerStarted": false})
	}
	ids := []string{cfg.Bot}
	if cfg.PlanInbox != "" {
		ids = []string{"reviewer/" + cfg.Bot}
	}
	if cfg.Lifecycle.Enabled {
		ids = append(ids, cfg.Sender)
	}
	for _, id := range ids {
		owner, err := publisherLock(cfg.Workspace, id)
		if err != nil {
			return err
		}
		defer owner.Close()
	}
	svc := service{cfg, os.Getenv("OLYMPUS_REVIEW_TOKEN"), os.Getenv("OLYMPUS_BOT_TOKEN"), os.Getenv("OLYMPUS_HISTORY_TOKEN"), slackwire.Client(&http.Client{Timeout: 15 * time.Second})}
	if cfg.GuestAPI {
		svc.github, svc.bot, svc.reader = "guest", "guest", "guest"
		svc.client = guestClient(dir, cfg.Guest)
	}
	e := engine{ready: cfg.ready, Journal: &state, source: svc, store: beads{filepath.Join(dir, "tasks"), cfg.Handle}, worker: bridge{filepath.Join(dir, "connect")}, now: time.Now, paused: reviewerPaused}
	// A newly enrolled member can start paused, before its first scan.
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		if privatejson.WriteDurable(path, state, 0600) != nil {
			return invalid
		}
	}
	reports := startReports(path, filepath.Join(dir, "report.json"), func() bool { return authorPaused() || reviewerPaused() || exists(drain) })
	defer reports.stop()
	e.save = func() error {
		if privatejson.WriteDurable(path, state, 0600) != nil {
			return invalid
		}
		reports.refresh()
		return nil
	}
	authorAPI := svc
	authorAPI.github = os.Getenv("OLYMPUS_AUTHOR_TOKEN")
	authorAPI.bot = os.Getenv("OLYMPUS_AUTHOR_BOT_TOKEN")
	co := coordinator{engine: &e, api: authorAPI, git: repository{filepath.Join(dir, "objects"), "https://github.com/" + cfg.Repo + ".git", authorAPI.github, cfg.Author}, author: bridge{filepath.Join(dir, "connect-author")}, graph: beads{filepath.Join(dir, "tasks"), cfg.Lifecycle.Writer}, available: cfg.writer().ready, stopped: authorPaused}
	socketWake := func(wait context.Context) <-chan struct{} {
		wake := make(chan struct{}, 1)
		path := filepath.Join(dir, "connect-wake")
		if cfg.GuestAPI && !reviewerPaused() && !exists(drain) && exists(filepath.Join(dir, "mentions.json")) && exists(path) && len(state.InboxRevision) == 64 && state.Listener {
			cmd := transport(wait, path, cfg.Guest)
			cmd.Stdin = strings.NewReader(state.InboxRevision)
			go func() {
				if cmd.Run() == nil {
					wake <- struct{}{}
				}
			}()
		}
		return wake
	}
	routed := false
	if feed != nil {
		ctx = context.WithValue(ctx, intakeKey{}, workerIntake{incoming: incoming, wake: socketWake, route: func(pass context.Context) error {
			if reviewerPaused() || exists(drain) {
				return changed
			}
			routed = true
			return e.mentions(pass, svc, dir)
		}})
	}
	var schedule retrySchedule
	delay := time.Minute
	for ctx.Err() == nil && !exists(drain) {
		if !paused() {
			started := time.Now().UTC()
			var pass githubPass
			err := e.lockedReviewCycle(context.WithValue(ctx, passKey{}, &pass), svc, dir)
			if err == nil && cfg.Lifecycle.Enabled && !exists(drain) && !reviewerPaused() {
				err = co.cycle(ctx)
			}
			if err != nil && cfg.Lifecycle.Enabled && !errors.Is(err, invalid) && !authorPaused() && !reviewerPaused() && !exists(drain) {
				if noticeErr := co.alert(ctx, err); noticeErr != nil {
					err = errors.Join(err, noticeErr)
				}
			}
			if errors.Is(err, invalid) {
				return invalid
			}
			state.Problem = ""
			if err != nil {
				state.Problem = err.Error()
			}
			delay = schedule.next(time.Minute, err)
			// A failed job must not slow delivery for another Slack conversation.
			if state.Mentions != nil {
				delay = min(delay, time.Minute)
			}
			state.NextScan = time.Now().UTC().Add(delay)
			success := err == nil && !reviewerPaused() && !exists(drain) && ctx.Err() == nil
			if err = e.save(); err != nil {
				return err
			}
			if success && feed != nil && feed.github != nil {
				feed.completeScheduled(started, state.Mentions, pass)
			}
		}
		if paused() {
			reports.refresh()
		}
		if routed {
			routed = false
			continue
		}
		until := time.Now().Add(delay)
		wait, stop := context.WithDeadline(ctx, until)
		wake := socketWake(wait)
	idle:
		for time.Now().Before(until) && !exists(drain) {
			select {
			case <-githubIncoming:
				if !reviewerPaused() && !exists(drain) {
					if err := e.consumeGithub(wait, svc, feed); errors.Is(err, invalid) {
						stop()
						return invalid
					}
				}
			case <-incoming:
				break idle
			case <-wake:
				break idle
			case <-ctx.Done():
				stop()
				return nil
			case <-time.After(time.Second):
			}
		}
		stop()
	}
	return nil
}

// A second directory must not allow the same OS user to reuse a publisher.
func publisherLock(workspace, bot string) (*os.File, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, invalid
	}
	dir := filepath.Join(home, ".local", "state", "olympus", "publishers")
	if os.MkdirAll(dir, 0700) != nil {
		return nil, invalid
	}
	f, err := os.OpenFile(filepath.Join(dir, key(workspace, bot)), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, invalid
	}
	if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		f.Close()
		return nil, errors.New("publisher already in use or lock unavailable")
	}
	return f, nil
}
