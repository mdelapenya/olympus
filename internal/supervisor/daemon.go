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
	"slices"
	"sync"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/slackwire"
	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/teamlan"
)

func guestClient(dir, guest string) *http.Client {
	return repositoryClient(dir, guest, "")
}
func repositoryClient(dir, guest, repo string) *http.Client {
	return slackwire.Client(&http.Client{Timeout: 30 * time.Second, Transport: providerBridge{path: filepath.Join(dir, "connect-provider"), guest: guest, repo: repo}})
}

// A channel checkpoint is the durable fan-out log. Only the scanner writes
// it. Each consumer verifies the exact thread under its own identity and
// deduplicates replay against its independent execution journal.
type channelRef struct{ Thread, Actor, Via, Digest string }
type channelState struct {
	Started    time.Time
	Incomplete bool `json:",omitempty"`
	Version    int
	LastScan   time.Time
	Reader     string
	Backlog    SlackBacklog
	Replies    map[string]ReplyCursor
	Pending    map[string]map[string]channelRef
}
type subscription struct {
	github               *githubInbox
	githubWake           chan struct{}
	slackRecipientCursor assignment.Digest
	consumed             time.Time // member loop only
	cursor               string
	slackMu              sync.Mutex
	policy               Policy
	audience             []Policy
	dir, path            string
	config               mentionConfig
	wake                 chan struct{}
}
type channelGroup struct {
	members     []*subscription
	since, path string
}

func readPrivate(path string, value any) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return invalid
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, value) != nil {
		return invalid
	}
	return nil
}

func (f *subscription) deliver(queue func(string, string, string, string, string)) error {
	var st channelState
	err := readPrivate(f.path, &st)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || st.Version != 1 || st.Pending == nil {
		return invalid
	}
	for ts, r := range st.Pending[f.policy.Bot] {
		queue(ts, r.Thread, r.Actor, r.Via, r.Digest)
	}
	if !st.Incomplete && !st.Backlog.pending() {
		f.consumed = st.Started
	}
	return nil
}

func loadGroups(root string) (map[string]*channelGroup, error) {
	var handles []string
	if readPrivate(filepath.Join(root, "daemon.json"), &handles) != nil || len(handles) == 0 {
		return nil, invalid
	}
	slices.Sort(handles)
	groups := map[string]*channelGroup{}
	seen := map[string]bool{}
	for _, handle := range handles {
		if !name.MatchString(handle) || handle == "." || handle == ".." {
			return nil, invalid
		}
		dir := filepath.Join(root, handle)
		info, err := os.Lstat(dir)
		var p Policy
		if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 || readPrivate(filepath.Join(dir, "policy.json"), &p) != nil || !p.valid() || p.Handle != handle || !p.GuestAPI {
			return nil, invalid
		}
		// The member pass reports its enrollment error. Other readers in
		// the same channel keep their own history and delivery eligibility.
		cfg, _ := readMentionConfig(dir, p)
		id := key(p.Workspace, p.Bot)
		if seen[id] {
			return nil, invalid
		}
		seen[id] = true
		k := key(p.Workspace, p.Channel)
		g := groups[k]
		if g == nil {
			g = &channelGroup{since: cfg.Since}
			groups[k] = g
		}
		if cfg.Since != "" && (g.since == "" || slackTime(cfg.Since).Before(slackTime(g.since))) {
			g.since = cfg.Since
		}
		g.members = append(g.members, &subscription{policy: p, dir: dir, config: cfg, wake: make(chan struct{}, 1)})
	}
	for k, g := range groups {
		// A changed audience must rediscover older threads from its own cutoffs.
		var audience []string
		var policies []Policy
		for _, f := range g.members {
			audience = append(audience, f.policy.Bot, key(f.config))
			policies = append(policies, f.policy)
		}
		g.path = filepath.Join(root, "channel-"+key(k, audience)+".json")
		for _, f := range g.members {
			f.path = g.path
			f.audience = policies
		}
	}
	return groups, nil
}

func (g *channelGroup) scan(ctx context.Context, s service) error {
	started := time.Now().UTC()
	var st channelState
	if err := readPrivate(g.path, &st); os.IsNotExist(err) {
		st = channelState{Version: 1, Pending: map[string]map[string]channelRef{}}
	} else if err != nil || st.Version != 1 || st.Pending == nil {
		return invalid
	}
	// A failed commit discards the in-memory pass. A retry always begins at
	// the last durable cursor, including after a reader change or host crash.
	e := engine{Journal: &Journal{MentionBacklog: st.Backlog, ReplyCursors: st.Replies}, now: time.Now, paused: func() bool { return ctx.Err() != nil }, save: func() error { return nil }}
	// Prune only after the recipient has durably accepted the reference.
	// A waiting socket reference carries no text. Keep the history digest
	// until the recipient records evidence or finishes handling the mention.
	accepted := func(m *Mention) bool { return m != nil && (m.Phase != "waiting" || m.Digest != "") }
	journals := map[string]map[string]*Mention{}
	for _, f := range g.members {
		var state struct{ Mentions map[string]*Mention }
		if readPrivate(filepath.Join(f.dir, "journal.json"), &state) == nil {
			bot := f.policy.Bot
			journals[bot] = state.Mentions
			for ts := range st.Pending[bot] {
				if accepted(state.Mentions[ts]) {
					delete(st.Pending[bot], ts)
				}
			}
		}
	}
	changed := map[*subscription]bool{}
	err := e.scanMentions(ctx, s, g.since, func(m message, via string) {
		for _, f := range g.members {
			bot := f.policy.Bot
			if !slackTime(m.Ts).After(slackTime(f.config.Since)) || accepted(journals[bot][m.Ts]) || !addressed(m, bot) || !slackRosterID.MatchString(m.User) {
				continue
			}
			refs := st.Pending[bot]
			if refs == nil {
				refs = map[string]channelRef{}
				st.Pending[bot] = refs
			}
			if _, exists := refs[m.Ts]; !exists {
				refs[m.Ts] = channelRef{rootOf(m), m.User, via, key(m.User, m.Text)}
				changed[f] = true
			}
		}
	})
	if errors.Is(err, invalid) || ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	st.Backlog, st.Replies = e.MentionBacklog, e.ReplyCursors
	st.Incomplete = e.slackHistoryIncomplete
	if !st.Incomplete {
		st.Started = started
		st.LastScan = time.Now().UTC()
		st.Reader = s.Handle
	}
	if privatejson.WriteDurable(g.path, st, 0600) != nil {
		return invalid
	}
	for f := range changed {
		select {
		case f.wake <- struct{}{}:
		default:
		}
	}
	return err
}

func (g *channelGroup) reconcile(ctx context.Context) error {
	for _, f := range g.members {
		p := f.policy
		if disabled(f.dir) || p.ready(ctx) != nil {
			continue
		}
		if _, err := readMentionConfig(f.dir, p); err != nil {
			continue
		}
		s := service{p, "guest", "guest", "guest", guestClient(f.dir, p.Guest)}
		readerCtx := withSlackGate(withRetries(ctx, retryBook{}), f)
		if s.slackIdentity(readerCtx) != nil {
			continue
		}
		if err := g.scan(readerCtx, s); err == nil || errors.Is(err, invalid) {
			return err
		}
	}
	return unavailable
}
func disabled(dir string) bool {
	for _, file := range []string{"paused", "pause-reviewer", "drain"} {
		if _, err := os.Lstat(filepath.Join(dir, file)); !os.IsNotExist(err) {
			return true
		}
	}
	return false
}

func Daemon(ctx context.Context, args []string, diag io.Writer) int {
	if len(args) != 1 || !filepath.IsAbs(args[0]) {
		fmt.Fprintln(diag, "usage: olympus daemon /absolute/private/directory")
		return 2
	}
	if err := serveDaemon(ctx, args[0], diag); err != nil {
		fmt.Fprintln(diag, "daemon:", err)
		return 1
	}
	return 0
}

func serveDaemon(ctx context.Context, root string, diag io.Writer) error {
	lock, err := lockRuntimeRoot(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	selector, selected, err := readRuntimeSelector(root)
	if err != nil {
		return err
	}
	if selected {
		return serveSelectedDaemon(ctx, root, selector, diag)
	}
	if _, parentSelected, err := selectedRoot(root); err != nil || parentSelected {
		return errors.Join(errSelected, err)
	}
	groups, err := loadGroups(root)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	wg.Go(func() { teamlan.Run(ctx, root, lanMembers(groups)) })
	var logMu sync.Mutex
	reportWake := func(err error) {
		logMu.Lock()
		defer logMu.Unlock()
		fmt.Fprintln(diag, err)
	}
	hub, err := openGithubInbox(root, groups)
	if err != nil {
		reportWake(err)
	} else if hub != nil {
		wg.Go(func() { hub.run(ctx, reportWake) })
	}
	run := func(label string, interval time.Duration, fn func() error) {
		wg.Go(func() {
			var schedule retrySchedule
			for ctx.Err() == nil {
				err := fn()
				if err != nil && ctx.Err() == nil {
					logMu.Lock()
					fmt.Fprintln(diag, label, err)
					logMu.Unlock()
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(min(75*time.Second, schedule.next(interval, err))):
				}
			}
		})
	}
	for k, g := range groups {
		run("channel "+k, time.Minute, func() error { return g.reconcile(ctx) })
		for _, f := range g.members {
			run(f.policy.Handle, 5*time.Second, func() error {
				if _, err := os.Lstat(filepath.Join(f.dir, "drain")); !os.IsNotExist(err) {
					return nil
				}
				return runMember(ctx, "start", f.dir, io.Discard, f)
			})
		}
	}
	wg.Wait()
	return nil
}

func lanMembers(groups map[string]*channelGroup) map[string]teamlan.Member {
	members := map[string]teamlan.Member{}
	for _, g := range groups {
		for _, f := range g.members {
			p := f.policy
			members[p.Handle] = teamlan.Member{Guest: p.Guest, SandboxID: p.SandboxID, Ready: p.ready}
		}
	}
	return members
}

func LAN(ctx context.Context, args []string, out, diag io.Writer) int {
	if len(args) != 2 || !filepath.IsAbs(args[1]) {
		fmt.Fprintln(diag, "usage: olympus lan verify|install|status|endpoints|remove /absolute/private/directory")
		return 2
	}
	root := args[1]
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return 1
	}
	var groups map[string]*channelGroup
	if args[0] != "remove" {
		groups, err = loadGroups(root)
		if err != nil {
			fmt.Fprintln(diag, err)
			return 1
		}
	}
	if err := teamlan.Control(ctx, args[0], root, lanMembers(groups), out); err != nil {
		fmt.Fprintln(diag, "lan:", err)
		return 1
	}
	return 0
}

func (f *subscription) discoveryPending(mentions map[string]*Mention) bool {
	if f == nil {
		return false
	}
	var st channelState
	if readPrivate(f.path, &st) != nil || st.Version != 1 || st.LastScan.IsZero() || st.Incomplete || st.Backlog.pending() {
		return true
	}
	for _, c := range st.Replies {
		if c.ReadFailures < 2 && c.discoveryDue(f.config.Since) {
			return true
		}
	}
	// The scanner can prune a reference as soon as the journal owns it.
	for ts, j := range mentions {
		if j != nil && j.awaitingDiscovery() && slackTime(ts).After(slackTime(f.config.Since)) && f.config.allowed(f.policy, j.Actor) {
			return true
		}
	}
	for ts := range st.Pending[f.policy.Bot] {
		if j := mentions[ts]; j == nil || j.awaitingDiscovery() {
			return true
		}
	}
	return false
}
