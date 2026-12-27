package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Mention retains the reference and digest, never the Slack conversation.
type Mention struct {
	Job
	Actor, Digest, Via string
	Checked            time.Time
}

type mentionConfig struct {
	Since   string
	Senders []string
}
type inbox struct {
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
	if err != nil || json.Unmarshal(raw, &cfg) != nil || !stamp.MatchString(cfg.Since) || cfg.Since < strconv.FormatInt(s.Since.Unix(), 10)+".000000" {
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
	return e.receive(ctx, s, cfg, box)
}

func (e *engine) receive(ctx context.Context, s service, cfg mentionConfig, box inbox) error {
	if e.Mentions == nil {
		e.Mentions = map[string]*Mention{}
	}
	allowed := func(user string) bool {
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
	queue := func(ts, root, user, via, digest string) {
		if ts <= cfg.Since || !allowed(user) || !stamp.MatchString(ts) || !stamp.MatchString(root) || e.Mentions[ts] != nil {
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
	batch := e.MentionBacklog
	high := e.MentionHigh
	observe := func(m message) {
		high = max(high, m.Ts)
		if addressed(m, s.Bot) {
			queue(m.Ts, m.Ts, m.User, "Slack history", key(m.User, m.Text))
		}
	}
	oldest := max(cfg.Since, e.MentionThrough)
	if batch.Latest != "" {
		if err := s.readMessages(ctx, newSnapshot(), "", &messageScan{oldest: oldest, recent: true, observe: func(m message) {
			if addressed(m, s.Bot) {
				queue(m.Ts, m.Ts, m.User, "Slack history", key(m.User, m.Text))
			}
		}}); err != nil {
			return err
		}
	}
	err := s.readMessages(ctx, newSnapshot(), "", &messageScan{oldest: oldest, backlog: &batch, observe: observe})
	if err == nil {
		batch.Threads = nil
		e.MentionBacklog = batch
		e.MentionHigh = high
		if batch.Latest == "" {
			e.MentionThrough = high
		}
	}
	if len(e.Mentions) > 0 {
		if save := e.save(); save != nil {
			return save
		}
	}
	var pending []string
	for ts, j := range e.Mentions {
		if j == nil || ts != j.Request || !stamp.MatchString(ts) || !stamp.MatchString(j.Thread) || j.Execution != key("mention", s.Workspace, s.Channel, s.Bot, ts) {
			return invalid
		}
		if ts > cfg.Since && allowed(j.Actor) && j.Phase != "complete" && j.Phase != "retired" && j.Phase != "waiting-for-human" {
			pending = append(pending, ts)
		}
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
		problem := e.answer(ctx, s, j)
		if errors.Is(problem, invalid) {
			return problem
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
	return (m.Subtype == "" || m.Subtype == "bot_message") && strings.Count(m.Text, "<@") == 1 && strings.Contains(m.Text, "<@"+bot+">") && !marker.MatchString(m.Text)
}

func (e *engine) answer(ctx context.Context, s service, j *Mention) error {
	work, cancel := context.WithTimeout(ctx, time.Duration(s.TimeoutSeconds)*time.Second)
	defer cancel()
	snap := newSnapshot()
	var input message
	var thread []message
	read := func() error {
		snap = newSnapshot()
		input = message{}
		thread = nil
		return s.readMessages(work, snap, j.Thread, &messageScan{oldest: "0", observe: func(m message) {
			if m.Ts == j.Request {
				input = m
			}
			if m.Ts <= j.Request && len(m.Text) <= 8000 && !sensitive.MatchString(m.Text) {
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
	if input.Ts == "" {
		return unavailable
	}
	if input.User != j.Actor || !addressed(input, s.Bot) || sensitive.MatchString(input.Text) || len(input.Text) > 8000 || j.Digest != "" && j.Digest != key(input.User, input.Text) {
		if j.Phase != "waiting" {
			return changed
		}
		j.Phase = "retired"
		return e.save()
	}
	j.Digest = key(input.User, input.Text)
	// Exact review pings go directly to the existing assignment verifier.
	if r, ok := snap.Requests[s.Workspace+"/"+s.Channel+"/"+j.Request]; ok && r.Actor == j.Actor && !s.PlansOnly {
		e.Receipts[r.ID] = r
		j.Phase = "complete"
		j.Verdict = "REVIEW"
		return e.save()
	}
	if j.Phase == "verified" {
		return e.finishMention(work, j)
	}
	payload, _ := json.Marshal(struct {
		Trigger, Recipient, Message string
		Thread                      []message
	}{j.Via, s.Bot, j.Request, thread})
	if len(payload) > 220000 {
		return changed
	}
	if j.Phase == "waiting" || j.Phase == "starting" {
		if err := e.store.claim(work, j.Job); err != nil {
			return err
		}
		j.Phase = "starting"
		j.Started = e.now().UTC()
		if err := e.save(); err != nil {
			return err
		}
	}
	if j.Phase != "starting" && j.Phase != "running" {
		return invalid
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
		if input.Ts != j.Request || key(input.User, input.Text) != j.Digest || !addressed(input, s.Bot) || e.paused() {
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
	if err = e.notify(work, snap, &j.Job, "reply", res.Body); err != nil {
		return err
	}
	j.Phase = "verified"
	j.Verdict = res.Verdict
	if err = e.save(); err != nil {
		return err
	}
	return e.finishMention(work, j)
}
func (e *engine) finishMention(ctx context.Context, j *Mention) error {
	if j.Verdict != "HANDOFF" && j.Verdict != "REVIEW" {
		if err := e.store.close(ctx, j.Job, "answered in Slack thread "+j.Thread); err != nil {
			return err
		}
	}
	j.Phase = "complete"
	if j.Verdict == "HANDOFF" || j.Verdict == "REVIEW" {
		j.Phase = "waiting-for-human"
	}
	j.Ended = e.now().UTC()
	e.record(j.Job, e.Policy.Handle, e.Policy.Runtime, "mention-"+strings.ToLower(j.Verdict), e.now())
	return e.save()
}
