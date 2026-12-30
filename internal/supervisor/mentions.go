package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"strings"
	"time"
)

// Mention retains the reference and digest, never the Slack conversation.
type Mention struct {
	Anchor         string `json:",omitempty"`
	Subject        int    `json:",omitempty"`
	Owner          string `json:",omitempty"`
	Routing        string `json:",omitempty"`
	Operator       string `json:",omitempty"`
	Implementation int    `json:",omitempty"`
	Job
	Actor, Digest, Via string
	Checked            time.Time
	ReadFailures       int       `json:",omitempty"`
	RetryAt            time.Time `json:",omitzero"`
}

// Allow one reconciliation retry before isolating an unreadable thread
// from channel-wide reminders. Keep its references for eventual delivery.
func (j *Mention) awaitingDiscovery() bool {
	return j.Phase == "waiting" && j.ReadFailures < 2
}

type mentionConfig struct {
	SourceBranch string
	Since        string
	Senders      []string
}

func (cfg mentionConfig) allowed(s Policy, user string) bool {
	if user == "" || user == s.Bot {
		return false
	}
	if user == s.Sender || user == s.Chief || slices.Contains(cfg.Senders, user) {
		return true
	}
	for _, a := range s.AdditionalAuthors {
		if a.Bot == user {
			return true
		}
	}
	return false
}

type inbox struct {
	Revision  string
	Connected bool
	Refs      []struct{ Channel, Ts, Thread, User string }
}

func (r result) validFor(handle string) bool {
	if handle == "" {
		return r.valid()
	}
	return (r.Verdict == "ANSWER" || r.Verdict == "HANDOFF" || r.Verdict == "REVIEW") && len(r.Body) <= 1500 && strings.TrimSpace(r.Body) != "" && !strings.ContainsAny(r.Body, "<>@") && !strings.Contains(r.Body, "://") && !strings.Contains(r.Body, "[olympus:") && !sensitive.MatchString(r.Body)
}

func (e *engine) mentions(ctx context.Context, s service, dir string) error {
	path := filepath.Join(dir, "mentions.json")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || !s.GuestAPI {
		return invalid
	}
	raw, err := os.ReadFile(path)
	var cfg mentionConfig
	if err != nil || json.Unmarshal(raw, &cfg) != nil || !enrolled(cfg.Since, s.Since) {
		return invalid
	}
	for _, sender := range cfg.Senders {
		if !name.MatchString(sender) {
			return invalid
		}
	}
	if err = s.slackIdentity(ctx); err != nil {
		return err
	}
	check, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, err = transport(check, filepath.Join(dir, "connect-inbox"), s.Guest).Output()
	var box inbox
	if err != nil || len(raw) > 1<<20 || json.Unmarshal(raw, &box) != nil {
		box = inbox{}
	}
	e.Listener = box.Connected
	e.InboxRevision = box.Revision
	return e.receive(ctx, s, cfg, box)
}

func (e *engine) receive(ctx context.Context, s service, cfg mentionConfig, box inbox) error {
	if e.Mentions == nil {
		e.Mentions = map[string]*Mention{}
	}
	allowed := func(user string) bool { return cfg.allowed(s.Policy, user) }
	queue := func(ts, root, user, via, digest string) {
		if !slackTime(ts).After(slackTime(cfg.Since)) || !allowed(user) || !stamp.MatchString(ts) || !stamp.MatchString(root) {
			return
		}
		// A socket reference has no text. Merge the history digest before
		// the first live read, without replacing previously witnessed evidence.
		if prior := e.Mentions[ts]; prior != nil {
			if prior.Phase == "waiting" {
				if prior.Actor != user || prior.Thread != root || digest != "" && prior.Digest != "" && digest != prior.Digest {
					prior.Phase = "retired"
				} else if prior.Digest == "" {
					prior.Digest = digest
				}
			}
			return
		}
		id := key("mention", s.Workspace, s.Channel, s.Bot, ts)
		e.Mentions[ts] = &Mention{Job: Job{Request: ts, Thread: root, Execution: id, Bead: "review-" + id, Phase: "waiting"}, Actor: user, Via: via, Digest: digest}
	}
	for _, ref := range box.Refs {
		if ref.Channel == s.Channel {
			queue(ref.Ts, ref.Thread, ref.User, "Socket Mode", "")
		}
	}
	var err error
	if e.feed != nil {
		if cfg.SourceBranch != e.feed.config.SourceBranch || cfg.Since != e.feed.config.Since || !slices.Equal(cfg.Senders, e.feed.config.Senders) {
			return invalid
		}
		err = e.feed.deliver(queue)
	} else {
		err = e.scanMentions(ctx, s, cfg.Since, func(m message, via string) {
			if addressed(m, s.Bot) {
				queue(m.Ts, rootOf(m), m.User, via, key(m.User, m.Text))
			}
		})
	}
	if errors.Is(err, invalid) {
		return invalid
	}
	if save := e.save(); save != nil {
		return save
	}
	onlyRoute := ctx.Value(routingOnly{}) == true
	var pending []string
	for ts, j := range e.Mentions {
		if j == nil || ts != j.Request || !stamp.MatchString(ts) || !stamp.MatchString(j.Thread) || j.Execution != key("mention", s.Workspace, s.Channel, s.Bot, ts) {
			return invalid
		}
		if j.Phase == legacyHumanPhase {
			if j.Bead != "review-"+j.Execution || e.Writes[key(j.Execution, "reply")] != "sent" {
				return invalid
			}
			if closeErr := e.store.close(ctx, j.Job, "answered in Slack thread "+j.Thread); closeErr != nil {
				err = errors.Join(err, closeErr)
				continue
			}
			j.finishReply()
			if err := e.save(); err != nil {
				return err
			}
		}
		if e.now().Before(j.RetryAt) || onlyRoute && j.Phase != "waiting" {
			continue
		}
		if !slackTime(ts).After(slackTime(cfg.Since)) || !allowed(j.Actor) {
			continue
		}
		switch j.Phase {
		case "queued", "retired", "event":
			continue
		case "dispatched":
			if !e.native.recoverReview(s.Policy, j) {
				continue
			}
		case "complete":
			if !e.native.replay(j) && !e.native.recoverEvent(s.Policy, j) {
				continue
			}
		}
		pending = append(pending, ts)
	}
	// A handful of interrupted requests must not starve newer mentions.
	slices.SortFunc(pending, func(a, b string) int {
		if n := e.Mentions[a].Checked.Compare(e.Mentions[b].Checked); n != 0 {
			return n
		}
		return strings.Compare(a, b)
	})
	for _, ts := range pending[:min(4, len(pending))] {
		if e.paused() {
			break
		}
		j := e.Mentions[ts]
		j.Checked = e.now().UTC()
		before := j.Attempts
		problem := e.answer(ctx, s, j, cfg.SourceBranch)
		if errors.Is(problem, invalid) {
			return problem
		}
		if problem != nil && j.Phase == "waiting" && ctx.Err() == nil && retries(ctx).gate("slack") == nil {
			j.ReadFailures = min(8, j.ReadFailures+1)
			j.RetryAt = e.now().UTC().Add(retryDelay(time.Minute, j.ReadFailures))
		} else if problem == nil || j.Phase != "waiting" {
			j.ReadFailures = 0
			j.RetryAt = time.Time{}
		}
		err = errors.Join(err, problem)
		if j.Attempts != before {
			break
		}
	}
	if len(pending) > 0 {
		return errors.Join(err, e.save())
	}
	return err
}

func addressed(m message, bot string) bool {
	return (m.Subtype == "" || m.Subtype == "bot_message") && bot != "" && strings.Contains(m.Text, "<@"+bot+">") && !marker.MatchString(m.Text)
}

func (e *engine) answer(ctx context.Context, s service, j *Mention, branch string) error {
	work, cancel := context.WithTimeout(ctx, time.Duration(s.TimeoutSeconds)*time.Second)
	defer cancel()
	replyID := key(j.Execution, "reply")
	if j.Phase == "verified" || j.Phase == "running" && e.Writes[replyID] == "sent" {
		if j.Verdict == "" || e.Writes[replyID] != "sent" {
			return invalid
		}
		return e.finishMention(work, j)
	}
	snap := newSnapshot()
	var input message
	var rootSeen bool
	var thread []message
	read := func() error {
		snap = newSnapshot()
		input = message{}
		rootSeen = false
		thread = nil
		return s.readMessages(work, snap, j.Thread, &messageScan{oldest: "0", observe: func(m message) {
			if m.Ts == j.Thread {
				rootSeen = true
			}
			if m.Ts == j.Request {
				input = m
			}
			if m.Ts <= j.Request && len(m.Text) <= 8000 && !sensitive.MatchString(m.Text) {
				// Posting our own reply changes the root's counters and may
				// add thread_ts. Keep discovery metadata out of the checkpoint.
				m.Replies, m.LatestReply = 0, ""
				if m.Thread == m.Ts {
					m.Thread = ""
				}
				thread = append(thread, m)
				if len(thread) > 12 {
					thread = append(thread[:1], thread[2:]...)
				}
			}
		}})
	}
	if err := read(); err != nil {
		return err
	}
	if j.Phase == "running" && j.Verdict != "" && e.Writes[replyID] == "posting" && snap.Posts[replyID] {
		e.Writes[replyID] = "sent"
		if err := e.save(); err != nil {
			return err
		}
		return e.finishMention(work, j)
	}
	if input.Ts == "" && !(rootSeen && (j.Phase == "starting" || j.Phase == "waiting")) {
		return unavailable
	}
	if input.User != j.Actor || !addressed(input, s.Bot) || sensitive.MatchString(input.Text) || len(input.Text) > 8000 || j.Digest != "" && j.Digest != key(input.User, input.Text) {
		if j.Phase == "starting" {
			if err := e.store.close(work, j.Job, "mention withdrawn before release"); err != nil {
				return err
			}
		} else if j.Phase != "waiting" {
			return changed
		}
		j.Phase = "retired"
		return e.save()
	}
	j.Digest = key(input.User, input.Text)
	if e.native.recoverReview(s.Policy, j) {
		return e.adoptReview(work, s, j, snap.Requests[s.Workspace+"/"+s.Channel+"/"+j.Request])
	}
	if (j.Phase == "waiting" || e.native.replay(j)) && enrolled(input.Ts, s.Since) {
		if routed, err := e.routeLoop(work, s, j, input); err != nil || routed {
			return err
		}
	}
	if e.native.replay(j) {
		return changed
	}
	if j.Phase == "waiting" && enrolled(input.Ts, s.Since) {
		if g := e.session; g != nil && g.Sender == j.Actor {
			id := g.id(s.Policy)
			request := g.Request
			if request == "" {
				request = e.SessionRequests[id]
			}
			original := e.Mentions[request]
			if g.matches(s.Policy, input) || original != nil && original.Thread == j.Thread && g.follows(s.Policy, input, e.linkedPR(*g)) {
				if request == "" {
					if e.SessionRequests == nil {
						e.SessionRequests = map[string]string{}
					}
					e.SessionRequests[id] = j.Request
				}
				j.Phase = "dispatched"
				return e.save()
			}
		}
		if e.authorGrant != nil && e.authorGrant.matches(s.Policy, input) {
			j.Phase = "queued"
			j.Implementation = e.authorGrant.Issue
			return e.save()
		}
		routed, err := e.routeReview(input, j.Thread, e.now().UTC())
		if err != nil {
			return err
		}
		if routed {
			j.Phase = "complete"
			j.Verdict = "REVIEW"
			return e.save()
		}
	}
	// Review pings go directly to the existing assignment verifier.
	if r, ok := snap.Requests[s.Workspace+"/"+s.Channel+"/"+j.Request]; ok && r.Actor == j.Actor && !s.PlansOnly {
		if e.Receipts == nil {
			e.Receipts = map[string]Receipt{}
		}
		if existing := e.Receipts[r.ID]; existing.Head == "" {
			e.Receipts[r.ID] = r
		}
		j.Phase = "complete"
		j.Verdict = "REVIEW"
		return e.save()
	}
	if (j.Phase == "waiting" || e.native.recoverEvent(s.Policy, j) && e.Writes[replyID] == "sent") && e.native.accepts(s.Policy, j.Actor, j.Request) {
		e.refreshReviews(e.native.dir)
		e.bindEvent(j, input.Text)
		j.Phase = "event"
		j.Routing = ""
		return e.save()
	}
	if ctx.Value(routingOnly{}) == true {
		return nil
	}
	// Pin the normalized context for both the release and publication checks.
	originalThread := slices.Clone(thread)
	evidence, err := s.investigate(work, branch, input)
	if err != nil {
		return err
	}
	var source *investigation
	if evidence.Head != "" {
		source = &evidence
	}
	if j.Phase == "running" && j.Head != evidence.Head {
		return changed
	}
	j.Head = evidence.Head
	payload, _ := json.Marshal(struct {
		Trigger, Recipient, Message string
		Thread                      []message
		Source                      *investigation `json:",omitempty"`
	}{j.Via, s.Bot, j.Request, originalThread, source})
	if len(payload) > 220000 {
		return changed
	}
	if j.Phase == "waiting" {
		j.Phase = "starting"
		j.Started = e.now().UTC()
		if err := e.save(); err != nil {
			return err
		}
	}
	if err := workerOwnership(work, e.store, j.Job); err != nil {
		return err
	}
	check := func() error {
		if e.paused() {
			return changed
		}
		if err := e.ready(work); err != nil {
			return err
		}
		if err := e.store.verify(work, j.Job); err != nil {
			return err
		}
		if err := read(); err != nil {
			return err
		}
		if source != nil {
			current, err := s.investigate(work, branch, input)
			if err != nil {
				return err
			}
			if current != evidence {
				return changed
			}
		}
		if err := e.store.verify(work, j.Job); err != nil {
			return err
		}
		if !slices.Equal(thread, originalThread) || input.Ts != j.Request || key(input.User, input.Text) != j.Digest || !addressed(input, s.Bot) || e.paused() {
			return changed
		}
		return nil
	}
	job := j.Job
	job.mention = s.Handle
	job.discussion = string(payload)
	res, err := e.worker.run(work, s.Policy, job, func() error {
		if err := check(); err != nil {
			return err
		}
		if j.Phase == "starting" {
			j.Attempts++
			j.Phase = "running"
		}
		return e.save()
	})
	if err != nil {
		return err
	}
	if j.Phase != "running" || !res.validFor(s.Handle) {
		return interrupted
	}
	if err = check(); err != nil {
		return err
	}
	j.Verdict = res.Verdict // Saved atomically with the posting intent.
	if err = e.notify(work, snap, &j.Job, "reply", res.Body); err != nil {
		return err
	}
	return e.finishMention(work, j)
}
func (e *engine) finishMention(ctx context.Context, j *Mention) error {
	if err := e.store.close(ctx, j.Job, "answered in Slack thread "+j.Thread); err != nil {
		return err
	}
	j.finishReply()
	j.Ended = e.now().UTC()
	e.record(j.Job, e.Policy.Handle, e.Policy.Runtime, "mention-"+strings.ToLower(j.Verdict), e.now())
	return e.save()
}

// A conversational reply owns only its Slack task. Model output never
// grants work or opens a decision. A later exact grant can use the receipt.
func (j *Mention) finishReply() {
	j.Phase = "complete"
	if j.Verdict == "HANDOFF" || j.Verdict == "REVIEW" {
		j.Routing = "no matching assignment"
	}
}

// ReplyCursor is independent of channel pagination and Socket Mode. Through
// advances only after a complete read. Latest comes from the root metadata.
type ReplyCursor struct {
	Latest, Through string
	Count, Seen     int
	Checked         time.Time
}

func rootOf(m message) string {
	if m.Thread != "" {
		return m.Thread
	}
	return m.Ts
}

// Always inspect the newest roots and rotate through retained history. A
// reply can arrive on a root older than both enrollment and the last poll.
func (e *engine) scanMentions(ctx context.Context, s service, since string, visit func(message, string)) error {
	if e.ReplyCursors == nil {
		e.ReplyCursors = map[string]ReplyCursor{}
	}
	observe := func(m message) {
		root := rootOf(m)
		visit(m, "Slack history")
		if root != m.Ts || m.Replies <= 0 || m.LatestReply != "" && (!stamp.MatchString(m.LatestReply) || !slackTime(m.LatestReply).After(slackTime(since))) {
			return
		}
		c := e.ReplyCursors[root]
		c.Count = m.Replies
		c.Latest = laterStamp(c.Latest, m.LatestReply)
		e.ReplyCursors[root] = c
	}
	var err error
	batch := e.MentionBacklog
	if batch.Latest != "" {
		err = s.readMessages(ctx, newSnapshot(), "", &messageScan{oldest: "0", recent: true, observe: observe})
	}
	if readErr := s.readMessages(ctx, newSnapshot(), "", &messageScan{oldest: "0", singlePage: true, backlog: &batch, observe: observe}); readErr != nil {
		err = errors.Join(err, readErr)
	} else {
		e.MentionBacklog = SlackBacklog{Latest: batch.Latest}
	}
	var pending []string
	for root, c := range e.ReplyCursors {
		if !stamp.MatchString(root) || c.Latest != "" && !stamp.MatchString(c.Latest) || c.Through != "" && !stamp.MatchString(c.Through) {
			return invalid
		}
		if slackTime(c.Latest).After(slackTime(laterStamp(since, c.Through))) || c.Count != c.Seen {
			pending = append(pending, root)
		}
	}
	slices.SortFunc(pending, func(a, b string) int {
		x, y := e.ReplyCursors[a], e.ReplyCursors[b]
		if n := x.Checked.Compare(y.Checked); n != 0 {
			return n
		}
		return strings.Compare(y.Latest, x.Latest)
	})
	for _, root := range pending[:min(4, len(pending))] {
		if e.paused() {
			break
		}
		c := e.ReplyCursors[root]
		c.Checked = e.now().UTC()
		high := laterStamp(since, c.Through)
		readErr := s.readMessages(ctx, newSnapshot(), root, &messageScan{oldest: high, observe: func(m message) {
			if m.Ts == root {
				return
			}
			high = laterStamp(high, m.Ts)
			m.Thread = root
			visit(m, "Slack thread history")
		}})
		if readErr != nil {
			err = errors.Join(err, readErr)
		} else {
			c.Through = high
			c.Seen = c.Count
		}
		e.ReplyCursors[root] = c
		// Commit deduplicated receipts and the cursor in the same journal write.
		if save := e.save(); save != nil {
			return save
		}
	}
	return err
}
