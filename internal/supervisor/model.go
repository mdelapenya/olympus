// Package supervisor coordinates opt-in, Slack-first reviews on a single host.
package supervisor

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

type Policy struct {
	secondary                                               bool // derived from the operator grant, never from Slack
	AdditionalAuthors                                       [8]Candidate
	NewPRsOnly                                              bool
	GuestAPI                                                bool
	Role                                                    string
	PlanInbox                                               string
	PlansOnly                                               bool
	Lifecycle                                               Lifecycle
	Team, Repo, Workspace, Channel                          string
	Author, Sender, Reviewer, Handle, Bot, Chief            string
	Runtime, Guest, TeamRoot, SandboxID                     string
	TimeoutSeconds, MaxRuns, ReminderHours, EscalationHours int
	Zone                                                    string
	Since                                                   time.Time
}

var (
	name  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	login = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*(\[bot\])?$`)
	sha   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	stamp = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)
)

func (p Policy) senderFor(author string) string {
	if author == p.Author {
		return p.Sender
	}
	for _, peer := range p.AdditionalAuthors {
		if peer.Login == author {
			return peer.Bot
		}
	}
	return ""
}

func (p Policy) valid() bool {
	logins := map[string]bool{}
	bots := map[string]bool{}
	for _, peer := range append([]Candidate{{p.Author, p.Sender}, {p.Reviewer, p.Bot}}, p.AdditionalAuthors[:]...) {
		if peer == (Candidate{}) {
			continue
		}
		user := strings.ToLower(strings.TrimSuffix(peer.Login, "[bot]"))
		if !login.MatchString(peer.Login) || !name.MatchString(peer.Bot) || logins[user] || bots[peer.Bot] {
			return false
		}
		logins[user] = true
		bots[peer.Bot] = true
	}
	if p.Lifecycle.Enabled && (len(logins) > 2 || p.NewPRsOnly) {
		return false
	}
	owner, repo, _ := strings.Cut(p.Repo, "/")
	_, err := time.LoadLocation(p.Zone)
	for _, s := range []string{p.Team, owner, repo, p.Handle, p.Guest, p.Bot, p.Sender, p.Workspace, p.Channel, p.Chief} {
		if !name.MatchString(s) {
			return false
		}
	}
	return (p.Role == "" || p.Role == "engineer" || p.Role == "writer" && !p.Lifecycle.Enabled) && (!p.GuestAPI || !p.Lifecycle.Enabled) && (!p.PlansOnly || p.PlanInbox != "") && (p.PlanInbox == "" || (filepath.IsAbs(p.PlanInbox) && !p.Lifecycle.Enabled)) && p.validLifecycle() && filepath.IsAbs(p.TeamRoot) && name.MatchString(p.SandboxID) && err == nil && p.Zone != "" && login.MatchString(p.Author) && login.MatchString(p.Reviewer) &&
		!strings.EqualFold(p.Author, p.Reviewer) && p.Sender != p.Bot && (p.Runtime == "claude" || p.Runtime == "codex") &&
		p.TimeoutSeconds > 0 && p.TimeoutSeconds <= 240 && p.MaxRuns > 0 && p.ReminderHours > 0 && p.ReminderHours <= 40 && p.EscalationHours > 0 && p.EscalationHours <= 168 && !p.Since.IsZero()
}

type Receipt struct {
	Coverage                string `json:",omitempty"`
	ID, Thread, Actor, Head string
	PR                      int
	Disposition             string `json:",omitempty"`
	Seen                    time.Time
}

type Pull struct {
	ReplyID               int64
	ReplyKey              string
	Number                int
	Head, Base, Author    string
	Open, Assigned, Empty bool
}

type Review struct{ Head, Verdict, Link, Digest string }

func normalizedVerdict(v string) string {
	switch v {
	case "APPROVE", "APPROVED":
		return "APPROVED"
	case "REQUEST_CHANGES", "CHANGES_REQUESTED":
		return "CHANGES_REQUESTED"
	}
	return ""
}
func reviewBody(j Job, r result) string {
	return r.Body + "\n\n" + j.Head + " [olympus:" + j.Execution + "]"
}
func reviewDigest(body string) string { return key(strings.ReplaceAll(body, "\r\n", "\n")) }

type Snapshot struct {
	authorPR      int
	wakeReady     map[int]bool
	details       map[int]bool // Scope-verified exact detail for this pass.
	excluded      map[int]string
	blocked       map[int]error // Incomplete evidence for individual PRs in this pass.
	Requests      map[string]Receipt
	Pulls         map[int]Pull
	Reviews       map[string]Review
	Posts         map[string]bool
	Announcements map[string]bool
}

type Job struct {
	ExpectedVerdict, PublicationDigest string
	discussion                         string
	plan, reply                        bool
	mention                            string
	Parent, Depends                    string
	Pull
	Thread, Request, Bead, Execution, Phase, Link, Verdict string
	Started, Deadline, Escalate, Ended                     time.Time
	Revoked                                                bool      `json:",omitempty"`
	RetiredAt                                              time.Time `json:",omitzero"`
	Preparations                                           int       `json:",omitempty"`
	PreparationFailure                                     string    `json:",omitempty"`
	ReviewInterrupted                                      bool      `json:",omitempty"`
	Generation, Attempts                                   int
	Inherited                                              bool
}

// An old ping can be discovered again after reassignment. Compare its
// Slack timestamp, not the time at which this host recovered the receipt.
func (j *Job) freshRequest(r Receipt) bool {
	if j == nil {
		return true
	}
	if j.RetiredAt.IsZero() {
		return j.Phase != "retired" && !j.Revoked
	}
	if j.Phase == "retired" && r.ID == j.Request {
		return false
	}
	ts := r.ID[strings.LastIndexByte(r.ID, '/')+1:]
	return slackTime(ts).After(j.RetiredAt)
}
func slackTime(ts string) time.Time {
	value, err := assignment.ParseSlackStamp(ts)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(value.Sec, int64(value.Nsec)).UTC()
}
func enrolled(ts string, since time.Time) bool {
	at := slackTime(ts)
	return !at.IsZero() && !at.Before(since)
}
func laterStamp(a, b string) string {
	if slackTime(a).After(slackTime(b)) {
		return a
	}
	return b
}

type Journal struct {
	reconciliation         *reconciliationOwner
	slackHistoryIncomplete bool
	primaryReviewPolicy    *Policy
	launch                 func(string, *os.File) error
	ThreadSessions         map[string]SessionStatus `json:",omitempty"`
	AuthorAssignment       string                   `json:",omitempty"`
	AuthorPR               int                      `json:",omitempty"`
	native                 *reviewEnrollment
	ReviewSessions         map[int]ReviewSession `json:",omitempty"`
	SessionRequests        map[string]string     `json:",omitempty"`
	session                *SessionGrant
	authorGrant            *implementationGrant
	Implementations        map[int]*Job `json:",omitempty"`
	routes                 map[string]Policy
	Repositories           map[string]*RepositoryReviews `json:",omitempty"`
	Providers              retryBook                     `json:",omitempty"`
	feed                   *subscription                 // daemon only, never persisted
	InboxRevision          string
	Mentions               map[string]*Mention
	MentionBacklog         SlackBacklog
	MentionScanScope       string `json:",omitempty"`
	ReplyCursors           map[string]ReplyCursor
	Listener               bool
	Plans                  map[string]*PlanReview
	Backlog                SlackBacklog
	Issues                 map[int]*Delivery
	History                []RunRecord
	Version                int
	Policy                 Policy
	Receipts               map[string]Receipt
	Jobs                   map[int]*Job
	Writes                 map[string]string
	Runs                   int
	LastScan, NextScan     time.Time
	Problem                string
}

// Read-only compatibility with version 1 journals created before reply finalization.
const legacyHumanPhase = "waiting-for-human"

func key(parts ...any) string {
	data, _ := json.Marshal(parts)
	return fmt.Sprintf("%x", sha256.Sum256(data))[:24]
}
func (p Policy) url(n int) string { return fmt.Sprintf("https://github.com/%s/pull/%d", p.Repo, n) }

// Accept one explicit primary-repository PR target. A bare issue number
// in the following sentence is context, never a second assignment.
var linkedReview = regexp.MustCompile(`(?i)^(?:please +)?review +(?:pr +)?(<?https://github\.com/\S+)(?: +(?:at +)?([0-9a-f]{40})[.,;:!?]*)?(?: +(.*))?$`)
var otherReview = regexp.MustCompile(`(?i)\b(?:pr|pull request|review) *#?[0-9]+\b|\b[0-9a-f]{40}\b`)
var issueContext = regexp.MustCompile(`^https://github\.com/([a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+)/issues/[1-9][0-9]*$`)

func (p Policy) directedReview(match []string) (int, string, bool) {
	// Without a pin, require a sentence boundary so a malformed SHA
	// cannot silently turn into a request for the current head.
	if match[2] == "" && match[3] != "" && !strings.HasSuffix(match[1], ".") {
		return 0, "", false
	}
	if otherReview.MatchString(match[3]) || strings.Contains(strings.ToLower(match[3]), "to:") {
		return 0, "", false
	}
	for _, f := range strings.Fields(match[3]) {
		if !strings.Contains(f, "://") {
			continue
		}
		f = strings.TrimRight(f, ".,;:!?")
		if strings.HasPrefix(f, "<") && strings.HasSuffix(f, ">") {
			f, _, _ = strings.Cut(f[1:len(f)-1], "|")
		}
		if issue := issueContext.FindStringSubmatch(f); issue == nil || issue[1] != p.Repo {
			return 0, "", false
		}
	}
	ref := strings.TrimRight(match[1], ".,;:!?")
	if strings.HasPrefix(ref, "<") && strings.HasSuffix(ref, ">") {
		ref, _, _ = strings.Cut(ref[1:len(ref)-1], "|")
	}
	n, err := strconv.Atoi(ref[strings.LastIndex(ref, "/")+1:])
	return n, strings.ToLower(match[2]), err == nil && n > 0 && ref == p.url(n)
}

var shortReview = regexp.MustCompile(`(?i)^(?:please +)?review +(?:pr +)?#([1-9][0-9]*)[.!?]?$`)

// A shared review addresses a contiguous group before the same request.
// Never remove mentions in the body: those can describe different jobs.
var slackRecipient = regexp.MustCompile(`^<@[UW][A-Z0-9]+>,?$`)

func sharedReview(text, bot string) (string, bool) {
	body, addressed := slackDirectedBody(text, bot)
	if !addressed || !slackReviewAsk.MatchString(body) {
		return "", false
	}
	return "<@" + bot + "> " + body, true
}

// Normalize only the request parser's input. Evidence uses the full message.
func (p Policy) request(actor, ts, thread, text string, now time.Time) (Receipt, bool) {
	if actor != p.Sender || slackTime(ts).IsZero() || slackTime(thread).IsZero() {
		return Receipt{}, false
	}
	shared := !p.Lifecycle.Enabled && strings.Count(text, "<@") > 1
	if shared {
		var ok bool
		if text, ok = sharedReview(text, p.Bot); !ok {
			return Receipt{}, false
		}
	}
	fields := strings.Fields(text)
	r := Receipt{ID: p.Workspace + "/" + p.Channel + "/" + ts, Actor: actor, Thread: thread, Seen: now.UTC()}
	if body, addressed := slackDirectedBody(text, p.Bot); !p.Lifecycle.Enabled && addressed {
		if n, head, ok := p.naturalReview(body); ok {
			r.PR, r.Head = n, head
			return r, true
		}
	}
	if p.secondary {
		// Secondary repositories always require a canonical, explicitly addressed PR.
		if len(fields) < 3 || strings.TrimSuffix(fields[0], ",") != "<@"+p.Bot+">" {
			return Receipt{}, false
		}
		fields = fields[1:]
		if strings.EqualFold(fields[0], "please") {
			fields = fields[1:]
		}
		if len(fields) < 2 || len(fields) > 3 || !strings.EqualFold(fields[0], "review") {
			return Receipt{}, false
		}
		ref := fields[1]
		if strings.HasPrefix(ref, "<") && strings.HasSuffix(ref, ">") {
			ref = ref[1 : len(ref)-1]
		}
		n, err := strconv.Atoi(ref[strings.LastIndex(ref, "/")+1:])
		if err != nil || n <= 0 || ref != p.url(n) {
			return Receipt{}, false
		}
		r.PR = n
		if len(fields) == 3 {
			if !sha.MatchString(fields[2]) {
				return Receipt{}, false
			}
			r.Head = fields[2]
		}
		return r, true
	}
	// A short request identifies the PR. Only GitHub can supply its head.
	if !p.Lifecycle.Enabled && len(fields) > 1 && strings.TrimSuffix(fields[0], ",") == "<@"+p.Bot+">" {
		body := strings.Join(fields[1:], " ")
		if match := linkedReview.FindStringSubmatch(body); match != nil {
			var ok bool
			r.PR, r.Head, ok = p.directedReview(match)
			return r, ok && strings.Count(text, "<@") == 1
		}
		if match := shortReview.FindStringSubmatch(body); match != nil {
			n, err := strconv.Atoi(match[1])
			r.PR = n
			return r, err == nil
		}
	}
	// The legacy URL/SHA protocol cannot resolve competing targets.
	if shared || !p.Lifecycle.Enabled && reference(p.Repo, text) < 0 {
		return Receipt{}, false
	}
	var to, mention int
	for i, f := range fields {
		switch {
		case f == "to:":
			if i+1 >= len(fields) || fields[i+1] != p.Handle {
				return Receipt{}, false
			}
			to++
		case strings.HasPrefix(f, "<@"):
			if f != "<@"+p.Bot+">" {
				return Receipt{}, false
			}
			mention++
		case sha.MatchString(f):
			if r.Head != "" {
				return Receipt{}, false
			}
			r.Head = f
		case strings.HasPrefix(strings.Trim(f, "<>"), "https://github.com/"):
			if r.PR != 0 {
				return Receipt{}, false
			}
			s := strings.Trim(f, "<>")
			n, err := strconv.Atoi(s[strings.LastIndex(s, "/")+1:])
			if err != nil || n <= 0 || s != p.url(n) {
				return Receipt{}, false
			}
			r.PR = n
		}
	}
	return r, to <= 1 && mention == 1 && strings.Count(text, "<@") == 1 && r.PR > 0 && r.Head != ""
}

// Business hours are 09:00 to 17:00 Monday through Friday in the team's zone.
func business(t time.Time, h int, zone string) time.Time {
	loc, _ := time.LoadLocation(zone)
	t = t.In(loc)
	left := time.Duration(h) * time.Hour
	for left > 0 {
		start := time.Date(t.Year(), t.Month(), t.Day(), 9, 0, 0, 0, loc)
		end := start.Add(8 * time.Hour)
		if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday || !t.Before(end) {
			t = start.AddDate(0, 0, 1)
			continue
		}
		if t.Before(start) {
			t = start
		}
		d := min(end.Sub(t), left)
		t = t.Add(d)
		left -= d
	}
	return t.UTC()
}
