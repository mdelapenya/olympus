package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/observation"
)

// Mention retains the reference and digest, never the Slack conversation.
type Mention struct {
	Anchor         string `json:",omitempty"`
	Subject        int    `json:",omitempty"`
	Owner          string `json:",omitempty"`
	Routing        string `json:",omitempty"`
	SubjectRepo    string `json:",omitempty"`
	SubjectKind    string `json:",omitempty"`
	SourceRevision string `json:",omitempty"`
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

type slackEnrollmentContext struct{}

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
	if !s.GuestAPI {
		return nil
	}
	cfg, err := readMentionConfig(dir, s.Policy)
	if err != nil {
		return err
	}
	if err = s.slackIdentity(ctx); err != nil {
		return err
	}
	check, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, err := transport(check, filepath.Join(dir, "connect-inbox"), s.Guest).Output()
	var box inbox
	if err != nil || len(raw) > 1<<20 || json.Unmarshal(raw, &box) != nil {
		box = inbox{}
	}
	e.Listener = box.Connected
	e.InboxRevision = box.Revision
	return e.receive(ctx, s, cfg, box)
}

func (e *engine) receive(ctx context.Context, s service, cfg mentionConfig, box inbox) error {
	ctx = context.WithValue(ctx, slackEnrollmentContext{}, cfg)
	if e.Mentions == nil {
		e.Mentions = map[string]*Mention{}
	}
	allowed := func(user string) bool { return cfg.allowed(s.Policy, user) }
	queue := func(ts, root, user, via, digest string) {
		if !slackTime(ts).After(slackTime(cfg.Since)) || slackTime(root).IsZero() || slackTime(ts).Before(slackTime(root)) || user == "" || !allowed(user) && digest == "" {
			return
		}
		// A socket reference has no text. Merge the history digest before
		// the first live read, without replacing previously witnessed evidence.
		if prior := e.Mentions[ts]; prior != nil {
			if prior.Phase == "waiting" {
				if prior.Actor != user || prior.Thread != root || digest != "" && prior.Digest != "" && digest != prior.Digest {
					prior.Phase = "retired"
					prior.Routing = "slack-evidence-changed"
				} else if prior.Digest == "" {
					prior.Digest = digest
				}
			}
			return
		}
		id := key("mention", s.Workspace, s.Channel, s.Bot, ts)
		e.Mentions[ts] = &Mention{Job: Job{Request: ts, Thread: root, Execution: id, Bead: "review-" + id, Phase: "waiting"}, Actor: user, Via: via, Digest: digest}
		if !allowed(user) && e.reconciliation == nil {
			e.Mentions[ts].Phase = "retired"
			e.Mentions[ts].Routing = "sender-ineligible"
		}
	}
	for _, ref := range box.Refs {
		if ref.Channel == s.Channel {
			queue(ref.Ts, ref.Thread, ref.User, "Socket Mode", "")
		}
	}
	var err error
	if e.feed != nil && cfg.SourceBranch == e.feed.config.SourceBranch && cfg.Since == e.feed.config.Since && slices.Equal(cfg.Senders, e.feed.config.Senders) {
		err = e.feed.deliver(queue)
	} else {
		scope := key(s.Workspace, s.Channel, s.Bot, cfg.Since, cfg.Senders)
		if e.MentionScanScope != "" && e.MentionScanScope != scope {
			e.MentionBacklog = SlackBacklog{}
			e.ReplyCursors = nil
		}
		e.MentionScanScope = scope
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
		if !slackTime(ts).After(slackTime(cfg.Since)) || !allowed(j.Actor) && e.reconciliation == nil {
			continue
		}
		switch j.Phase {
		case "queued", "retired", "event", "typed":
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
			if !slackTime(m.Ts).After(slackTime(j.Request)) && len(m.Text) <= 8000 && !sensitive.MatchString(m.Text) {
				// Posting our own reply changes the root's counters and may
				// add thread_ts. Keep discovery metadata out of the checkpoint.
				m.Replies, m.LatestReply, m.ReplyCountKnown = 0, "", false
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
	if !j.matchesSlack(s.Policy, input) || sensitive.MatchString(input.Text) || len(input.Text) > 8000 {
		if j.Phase == "starting" {
			if err := e.store.close(work, j.Job, "mention withdrawn before release"); err != nil {
				return err
			}
		} else if j.Phase != "waiting" {
			return changed
		}
		j.Phase = "retired"
		j.Routing = "slack-evidence-changed"
		return e.save()
	}
	j.Digest = key(input.User, input.Text)
	j.SourceRevision = slackMentionRevision(s.Policy, input)
	if e.reconciliation != nil {
		return e.reconcileSlackMessage(work, s, j, input)
	}
	if e.native.recoverReview(s.Policy, j) {
		r := snap.Requests[s.Workspace+"/"+s.Channel+"/"+j.Request]
		if r.PR > 0 {
			j.setSlackTarget(slackWorkTarget{s.Repo, "pull", r.PR})
		}
		err := e.adoptReview(work, s, j, r)
		if err != nil {
			_, reason := slackAssociation(s.Policy, input)
			if reason == "" {
				reason = "legacy-review-evidence-unverified"
			}
			j.Routing = reason
			return errors.Join(err, e.save())
		}
		return nil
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
		route, candidate, recognized := e.secondaryReview(input, j.Thread, e.now().UTC())
		if recognized && e.slackReviewFenced(route.Repo, candidate) {
			j.setSlackTarget(slackWorkTarget{route.Repo, "pull", candidate.PR})
			return e.ignoreSlack(j, "review-retired")
		}
		if recognized && e.native != nil {
			j.setSlackTarget(slackWorkTarget{route.Repo, "pull", candidate.PR})
			if !primaryNativeReviewSender(s.Policy, input.User) {
				return e.ignoreSlack(j, "sender-ineligible")
			}
			if e.native.secondary(route) == nil {
				j.Routing = "native-enrollment-missing"
				return e.save()
			}
		}
		routed, err := e.routeReview(input, j.Thread, e.now().UTC())
		if err != nil {
			return err
		}
		if routed {
			j.setSlackTarget(slackWorkTarget{route.Repo, "pull", candidate.PR})
			j.Phase = "complete"
			j.Verdict = "REVIEW"
			return e.save()
		}
	}
	// Review pings go directly to the existing assignment verifier.
	if r, ok := snap.Requests[s.Workspace+"/"+s.Channel+"/"+j.Request]; ok && r.Actor == j.Actor && !s.PlansOnly {
		j.setSlackTarget(slackWorkTarget{s.Repo, "pull", r.PR})
		if e.slackReviewFenced(s.Repo, r) {
			return e.ignoreSlack(j, "review-retired")
		}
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
		if target, reason := slackAssociation(s.Policy, input); reason != "" || target.number > 0 {
			if target.number > 0 {
				j.setSlackTarget(target)
			}
			if reason != "" || j.Owner == "" {
				return e.ignoreSlack(j, e.unboundSlackReason(target, reason))
			}
			if target.kind != "issues" && e.slackReviewFenced(target.repo, Receipt{ID: s.Workspace + "/" + s.Channel + "/" + j.Request, PR: target.number}) {
				return e.ignoreSlack(j, "review-retired")
			}
		}
		j.Phase = "event"
		j.Routing = ""
		return e.save()
	}
	if ctx.Value(routingOnly{}) == true {
		return nil
	}
	if target, reason := slackAssociation(s.Policy, input); reason != "" || target.number != 0 && target.kind != "issues" {
		j.setSlackTarget(target)
		return e.ignoreSlack(j, e.unboundSlackReason(target, reason))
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
		if !slices.Equal(thread, originalThread) || !j.matchesSlack(s.Policy, input) || e.paused() {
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
	Latest, Through           string
	Count, Seen               int
	Checked, LastFull         time.Time
	ZeroSamples, ReadFailures int
	Evidence                  *observation.ThreadState `json:",omitempty"`
}

func (c ReplyCursor) discoveryDue(since string) bool {
	return c.ZeroSamples == 1 || c.Count != c.Seen ||
		slackTime(c.Latest).After(slackTime(laterStamp(since, c.Through)))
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
	roots := map[string]message{}
	observe := func(m message) {
		root := rootOf(m)
		visit(m, "Slack history")
		if root != m.Ts || slackTime(root).IsZero() || !m.ReplyCountKnown || m.Replies < 0 ||
			m.LatestReply != "" && (!slackTime(m.LatestReply).After(slackTime(root)) || m.Replies == 0) {
			return
		}
		roots[root] = m
	}
	observeRoots := func() error {
		for root, m := range roots {
			c, known := e.ReplyCursors[root]
			if !known && (m.Replies == 0 || m.LatestReply != "" && !slackTime(m.LatestReply).After(slackTime(since))) {
				continue
			}
			scope, epoch := e.slackThreadScope(s, root)
			if c.Evidence != nil && (c.Evidence.Scope != scope || c.Evidence.Epoch != epoch) {
				c = ReplyCursor{}
			}
			if c.Count != m.Replies || c.Latest != m.LatestReply {
				c.ReadFailures = 0
			}
			c.Count, c.Latest = m.Replies, m.LatestReply
			evidence, err := c.rootEvidence(scope, epoch, m)
			if err != nil {
				return err
			}
			c.Evidence = &evidence
			if m.Replies == 0 {
				c.ZeroSamples = min(c.ZeroSamples+1, 2)
				if evidence.Settled {
					c.Seen, c.ReadFailures = 0, 0
				}
			} else {
				c.ZeroSamples = 0
			}
			e.ReplyCursors[root] = c
		}
		return nil
	}
	var err error
	e.slackHistoryIncomplete = false
	batch := e.MentionBacklog
	if batch.Latest != "" {
		err = s.readMessages(ctx, newSnapshot(), "", &messageScan{oldest: "0", recent: true, observe: observe})
	}
	if readErr := s.readMessages(ctx, newSnapshot(), "", &messageScan{oldest: "0", singlePage: true, backlog: &batch, observe: observe}); readErr != nil {
		err = errors.Join(err, readErr)
	} else {
		e.MentionBacklog = SlackBacklog{Latest: batch.Latest}
	}
	e.slackHistoryIncomplete = err != nil
	if !e.slackHistoryIncomplete {
		if err = observeRoots(); err != nil {
			return err
		}
	}
	var pending []string
	for root, c := range e.ReplyCursors {
		if !stamp.MatchString(root) || c.Latest != "" && !stamp.MatchString(c.Latest) || c.Through != "" && !stamp.MatchString(c.Through) {
			return invalid
		}
		rotating := c.Count > 0 && !c.LastFull.IsZero() && e.now().Sub(c.LastFull) >= 15*time.Minute
		if c.discoveryDue(since) || rotating {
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
		oldest := high
		if c.Count == 0 || c.Seen > c.Count || !c.LastFull.IsZero() && c.Checked.Sub(c.LastFull) >= 15*time.Minute {
			oldest = "0"
		}
		var verifiedRoot message
		var replies []message
		var advertisedSeen bool
		readErr := s.readMessages(ctx, newSnapshot(), root, &messageScan{oldest: oldest, observe: func(m message) {
			if m.Ts == root {
				verifiedRoot = m
				return
			}
			replies = append(replies, m)
			advertisedSeen = advertisedSeen || m.Ts == c.Latest
			high = laterStamp(high, m.Ts)
			m.Thread = root
		}})
		scope, epoch := e.slackThreadScope(s, root)
		evidence, evidenceErr := c.replyEvidence(scope, epoch, verifiedRoot, replies, oldest, readErr == nil, c.Checked)
		if evidenceErr == nil {
			c.Evidence = &evidence
			for _, m := range replies {
				visit(m, "Slack thread history")
			}
		} else {
			readErr = errors.Join(readErr, evidenceErr)
		}
		if readErr != nil {
			c.ReadFailures = min(c.ReadFailures+1, 8)
			err = errors.Join(err, readErr)
		} else if c.Count == 0 && evidence.Settled {
			c.ZeroSamples, c.Seen, c.ReadFailures = 2, 0, 0
			c.LastFull = c.Checked
		} else if c.Count > 0 && len(replies) > 0 && (c.Latest == "" || advertisedSeen) {
			c.Through = high
			c.Seen = c.Count
			c.ReadFailures = 0
			c.LastFull = c.Checked
		} else {
			c.ReadFailures = min(c.ReadFailures+1, 8)
		}
		e.ReplyCursors[root] = c
		// Commit deduplicated receipts and the cursor in the same journal write.
		if save := e.save(); save != nil {
			return save
		}
	}
	return err
}
