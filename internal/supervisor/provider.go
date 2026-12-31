package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/slackwire"
	"github.com/mdelapenya/olympus/internal/teamwatch"
	"github.com/mdelapenya/olympus/internal/wake"
)

type provider interface {
	scan(context.Context, *Journal) (Snapshot, error)
	confirm(context.Context, *Job) (Snapshot, error)
	post(context.Context, string, string, string) error
	publish(context.Context, Job, result) error
}

type service struct {
	Policy
	github, bot, reader string
	client              *http.Client
}

var unavailable = errors.New("provider read or identity verification failed")

func (s service) api(ctx context.Context, token, path string, in, out any) error {
	method := "GET"
	if in != nil {
		method = "POST"
	}
	return s.call(ctx, token, method, path, in, out)
}
func (s service) call(ctx context.Context, token, method, path string, in, out any) error {
	if f, ok := ctx.Value(slackGateKey{}).(*subscription); ok && strings.HasPrefix(path, slack) {
		return f.slackCall(ctx, func() error { return s.doCall(ctx, token, method, path, in, out) })
	}
	return s.doCall(ctx, token, method, path, in, out)
}
func (s service) doCall(ctx context.Context, token, method, path string, in, out any) error {
	var body bytes.Buffer
	if in != nil {
		if err := json.NewEncoder(&body).Encode(in); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, path, &body)
	if err != nil || token == "" {
		return unavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	provider := "github"
	if req.URL.Host == "slack.com" {
		provider = "slack"
	}
	b := retries(ctx)
	if err := b.gate(provider); err != nil {
		return err
	}
	operation := key(method, req.URL.Path)
	identity := path == github+"/graphql" || path == slack+"auth.test"
	global := identity || strings.HasPrefix(path, s.pulls()+"?") || strings.HasPrefix(path, slack+"conversations.history")
	meter, optional := ctx.Value(meterKey{}).(githubMeter)
	if optional && provider == "github" {
		if err := meter.reserve(); err != nil {
			return err
		}
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if global && ctx.Err() == nil {
			return b.fail(provider, "unreachable", "", identity, operation)
		}
		return unavailable
	}
	defer resp.Body.Close()
	if optional && provider == "github" {
		if err := meter.observe(resp); err != nil {
			return err
		}
	}
	if resp.StatusCode == 401 {
		return b.fail(provider, "authentication", "", identity, operation)
	}
	if resp.StatusCode == 429 || resp.StatusCode == 403 && resp.Header.Get("Retry-After") != "" {
		return b.fail(provider, "rate-limited", resp.Header.Get("Retry-After"), identity, operation)
	}
	if resp.StatusCode >= 500 && global {
		return b.fail(provider, "outage", resp.Header.Get("Retry-After"), identity, operation)
	}
	if resp.StatusCode/100 != 2 {
		return unavailable
	}
	data, err := slackwire.ReadResponse(resp.Body, 8<<20)
	if err != nil || json.Unmarshal(data, out) != nil {
		return unavailable
	}
	if !identity && b[provider].Operation == operation {
		delete(b, provider)
	}
	return nil
}

const slack = "https://slack.com/api/"
const github = "https://api.github.com"

func (s service) pulls() string { return github + "/repos/" + s.Repo + "/pulls" }
func (s service) identity(ctx context.Context) error {
	if err := s.githubIdentity(ctx); err != nil {
		return err
	}
	return s.slackIdentity(ctx)
}
func (s service) githubIdentity(ctx context.Context) error {
	var viewer struct {
		Data   struct{ Viewer struct{ Login string } }
		Errors []json.RawMessage
	}
	if err := s.api(ctx, s.github, github+"/graphql", map[string]string{"query": "{viewer{login}}"}, &viewer); err != nil {
		return err
	}
	if len(viewer.Errors) != 0 || viewer.Data.Viewer.Login != s.Reviewer {
		return retries(ctx).fail("github", "identity-mismatch", "", true, "")
	}
	retries(ctx).verified("github")
	return nil
}
func (s service) slackIdentity(ctx context.Context) error {
	return gatedSlack(ctx, s.verifySlackIdentity)
}
func (s service) verifySlackIdentity(ctx context.Context) error {
	for i, tok := range []string{s.bot, s.reader} {
		if i == 1 && tok == s.bot {
			break
		}

		var auth struct {
			OK     bool
			TeamID string `json:"team_id"`
			UserID string `json:"user_id"`
		}
		if err := s.api(ctx, tok, slack+"auth.test", nil, &auth); err != nil {
			return err
		}
		if !auth.OK || auth.TeamID != s.Workspace || tok == s.bot && auth.UserID != s.Bot {
			return retries(ctx).fail("slack", "identity-mismatch", "", true, "")
		}
	}
	retries(ctx).verified("slack")
	return nil
}

type message struct {
	User, Text, Ts, Subtype string
	Thread                  string `json:"thread_ts"`
	LatestReply             string `json:"latest_reply,omitempty"`
	Replies                 int    `json:"reply_count"`
	ReplyCountKnown         bool   `json:"-"`
	EditTS                  string `json:"-"`
}

func (m *message) UnmarshalJSON(data []byte) error {
	type fields message
	var response struct {
		fields
		ReplyCount *int `json:"reply_count"`
		Edited     struct{ Ts string }
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return err
	}
	*m = message(response.fields)
	if response.ReplyCount != nil {
		m.Replies, m.ReplyCountKnown = *response.ReplyCount, true
	}
	m.EditTS = response.Edited.Ts
	return nil
}

var marker = regexp.MustCompile(`\[olympus:([0-9a-f]{24})\]$`)

func (s service) messages(ctx context.Context, snap Snapshot, thread string) error {
	return s.readMessages(ctx, snap, thread, nil)
}

func (s service) readMessages(ctx context.Context, snap Snapshot, thread string, scan *messageScan) error {
	var backlog *SlackBacklog
	if scan != nil {
		backlog = scan.backlog
	}
	q := url.Values{"channel": {s.Channel}, "limit": {"100"}}
	if backlog != nil && backlog.Latest != "" {
		q.Set("latest", backlog.Latest)
	}
	path := "conversations.history"
	q.Set("oldest", strconv.FormatInt(max(int64(0), s.Since.Unix()), 10))
	if scan != nil && scan.oldest != "" {
		q.Set("oldest", scan.oldest)
	}
	if thread != "" {
		path = "conversations.replies"
		q.Set("ts", thread)
	}
	seen := map[string]message{}
	for page := 0; page < 100; page++ {
		var data struct {
			OK       bool
			Messages []message
			More     bool `json:"has_more"`
			Meta     struct {
				Cursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := s.api(ctx, s.reader, slack+path+"?"+q.Encode(), nil, &data); err != nil {
			return err
		}
		if !data.OK || data.Messages == nil {
			return unavailable
		}
		for _, m := range data.Messages {
			if slackTime(m.Ts).IsZero() {
				return unavailable
			}
			if thread == "" && m.Replies > 0 {
				if backlog != nil {
					backlog.Threads = append(backlog.Threads, m.Ts)
				} else if scan == nil {
					if err := s.messages(ctx, snap, m.Ts); err != nil {
						return err
					}
				}
			}
			root := m.Thread
			if root == "" {
				root = m.Ts
			}
			if thread != "" && root != thread {
				return unavailable
			}
			if prior, ok := seen[m.Ts]; ok {
				if prior.User != m.User || prior.Text != m.Text || prior.EditTS != m.EditTS || prior.Subtype != m.Subtype || rootOf(prior) != root {
					return unavailable
				}
				continue
			}
			seen[m.Ts] = m
			if scan != nil && scan.observe != nil {
				scan.observe(m)
			}
			if snap.Announcements != nil && (m.User == s.Bot || m.User == s.Sender) {
				if id := s.announcement(root, m.Text); id != "" {
					snap.Announcements[id] = true
				}
			}
			match := marker.FindStringSubmatch(m.Text)
			if scan != nil && match != nil && scan.authorMarker == match[1] && m.User == s.Sender {
				scan.root = root
				scan.timestamp = m.Ts
				return nil
			}
			if m.User == s.Bot && match != nil {
				snap.Posts[match[1]] = true
			}
			if !enrolled(m.Ts, s.Since) || m.Subtype != "" && m.Subtype != "bot_message" {
				continue
			}
			policy := s.Policy
			for _, peer := range s.AdditionalAuthors {
				if peer.Bot != "" && peer.Bot == m.User {
					policy.Sender = peer.Bot
					break
				}
			}
			if r, ok := policy.request(m.User, m.Ts, root, m.Text, time.Now()); ok && (snap.Pulls[r.PR].Author == "" || s.senderFor(snap.Pulls[r.PR].Author) == r.Actor) {
				if r.Head == "" {
					r.Head = snap.Pulls[r.PR].Head
				}
				snap.Requests[r.ID] = r
			}
		}
		if scan != nil && (scan.recent || scan.satisfied != nil && scan.satisfied()) {
			return nil
		}
		if data.Meta.Cursor == "" && data.More && backlog != nil && scan.singlePage && len(data.Messages) > 0 {
			backlog.Latest = data.Messages[len(data.Messages)-1].Ts
			return nil
		}
		if data.Meta.Cursor == "" {
			if backlog != nil {
				backlog.Latest = ""
			}
			if data.More {
				return unavailable
			}
			return nil
		}
		if backlog != nil && (page == 4 || scan.singlePage) {
			if len(data.Messages) == 0 {
				return unavailable
			}
			backlog.Latest = data.Messages[len(data.Messages)-1].Ts
			return nil
		}
		q.Set("cursor", data.Meta.Cursor)
	}
	return unavailable
}

// An announcement supplies evidence only inside the covered thread. It
// never authorizes the first review or transfers ownership.
func (s service) announcement(thread, text string) string {
	var ref, revision string
	for _, field := range strings.Fields(text) {
		field = strings.Trim(field, "<>")
		if strings.HasPrefix(field, "https://github.com/") {
			if ref != "" {
				return ""
			}
			ref = field
		}
		if sha.MatchString(field) {
			if revision != "" {
				return ""
			}
			revision = field
		}
	}
	if revision == "" || ref == "" {
		return ""
	}
	return key(thread, ref, revision)
}

type remotePR struct {
	Created     time.Time `json:"created_at"`
	Number      int
	Body, State string
	User        struct {
		Login string
		ID    uint64
	}
	Head, Base struct {
		SHA, Ref string
		Repo     struct {
			ID   uint64
			Name string `json:"full_name"`
		}
	}
	ChangedFiles *int `json:"changed_files"`
	bodyMissing  bool
}

// An omitted body in a reduced response carries no membership evidence.
// An explicit JSON null means the pull has no description.
func (pr *remotePR) UnmarshalJSON(data []byte) error {
	type fields remotePR
	wire := struct {
		*fields
		Body json.RawMessage
	}{fields: (*fields)(pr)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	pr.bodyMissing = wire.Body == nil
	pr.Body = ""
	if pr.bodyMissing {
		return nil
	}
	return json.Unmarshal(wire.Body, &pr.Body)
}

func (s service) convert(pr remotePR) (Pull, error) {
	if pr.Number <= 0 || !sha.MatchString(pr.Head.SHA) || !sha.MatchString(pr.Base.SHA) || pr.User.Login == "" || pr.State != "open" && pr.State != "closed" ||
		pr.Base.Repo.Name != "" && !strings.EqualFold(pr.Base.Repo.Name, s.Repo) {
		return Pull{}, unavailable
	}
	p := Pull{Number: pr.Number, Head: pr.Head.SHA, Base: pr.Base.SHA, Author: pr.User.Login, Open: pr.State == "open"}
	p.Empty = pr.ChangedFiles != nil && *pr.ChangedFiles == 0
	p.Assigned = slices.Contains(teamwatch.Reviewers(pr.Body), strings.TrimSuffix(strings.ToLower(s.Reviewer), "[bot]"))
	return p, nil
}
func evidenceKey(number int, execution string) string { return key("review", number, execution) }
func (s service) reviews(ctx context.Context, p Pull, snap Snapshot) error {
	for page := 1; page <= 100; page++ {
		var rows []struct {
			ID          int64
			Body, State string
			User        struct{ Login string }
			Commit      string `json:"commit_id"`
			Link        string `json:"html_url"`
		}
		if err := s.api(ctx, s.github, fmt.Sprintf("%s/%d/reviews?per_page=100&page=%d", s.pulls(), p.Number, page), nil, &rows); err != nil {
			return err
		}
		if rows == nil {
			return unavailable
		}
		for _, row := range rows {
			match := marker.FindStringSubmatch(row.Body)
			if row.User.Login != s.Reviewer || match == nil {
				continue
			}
			id := evidenceKey(p.Number, match[1])
			if _, exists := snap.Reviews[id]; exists {
				snap.Reviews[id] = Review{}
				continue
			}
			snap.Reviews[id] = Review{}
			if sha.MatchString(row.Commit) && row.ID > 0 && row.Link == s.url(p.Number)+"#pullrequestreview-"+strconv.FormatInt(row.ID, 10) && (row.State == "APPROVED" || row.State == "CHANGES_REQUESTED") {
				snap.Reviews[id] = Review{row.Commit, row.State, row.Link, reviewDigest(row.Body)}
			}
		}
		if len(rows) < 100 {
			return nil
		}
	}
	return unavailable
}
func newSnapshot() Snapshot {
	return Snapshot{wakeReady: map[int]bool{}, details: map[int]bool{}, excluded: map[int]string{}, blocked: map[int]error{}, Requests: map[string]Receipt{}, Pulls: map[int]Pull{}, Reviews: map[string]Review{}, Posts: map[string]bool{}, Announcements: map[string]bool{}}
}
func (s service) scan(ctx context.Context, state *Journal) (Snapshot, error) {
	jobs := state.Jobs
	snap := newSnapshot()
	if err := s.githubIdentity(ctx); err != nil {
		return snap, err
	}
	slackErr := s.slackIdentity(ctx)

	if s.secondary {
		for _, r := range state.Receipts {
			n := r.PR
			if snap.details[n] || snap.blocked[n] != nil || jobs[n] != nil && jobs[n].Phase != "retired" || !state.freshReviewRequest(r) {
				continue
			}
			if state.native != nil {
				if state.nativeRequest(r) == nil {
					continue
				}
				if _, err := s.pullFact(ctx, n, snap); err != nil {
					snap.blocked[n] = err
				}
			} else if err := s.detail(ctx, n, snap); err != nil {
				snap.blocked[n] = err
			}
		}
	}
	for page := 1; !s.secondary; page++ {
		var prs []remotePR
		if page > 100 {
			return snap, unavailable
		}
		if cache, ok := ctx.Value(authorPageKey{}).(*authorPages); ok && cache.policy == s.Policy {
			prs = cache.rows
			if prs == nil {
				break
			}
		} else if err := s.api(ctx, s.github, fmt.Sprintf("%s?per_page=100&page=%d", s.pulls(), page), nil, &prs); err != nil {
			return snap, err
		}
		if prs == nil {
			return snap, unavailable
		}
		for _, pr := range prs {
			p, err := s.convert(pr)
			if err != nil || p.Open && pr.bodyMissing {
				if pr.Number <= 0 || state.session != nil && state.session.Role == "author" {
					return snap, unavailable
				}
				snap.blocked[pr.Number] = unavailable
				continue
			}
			snap.observeAuthor(state.session, s.Policy, pr)
			if !p.Open || !p.Assigned {
				snap.excluded[p.Number] = "reassigned"
			}
			if state.native != nil && (state.nativeDetailInterest(p.Number) || !p.Assigned || !p.Open || s.senderFor(p.Author) == "") {
				if _, err := s.pullFact(ctx, p.Number, snap); err != nil {
					snap.blocked[p.Number] = err
				}
				if state.nativePR(p.Number) || !p.Assigned || !p.Open || s.senderFor(p.Author) == "" {
					continue
				}
			}
			if !p.Open || !p.Assigned {
				continue
			}
			if s.NewPRsOnly && pr.Created.IsZero() && s.senderFor(p.Author) != "" {
				if j := jobs[p.Number]; j != nil && j.Phase != "retired" {
					snap.blocked[p.Number] = unavailable
				}
				continue
			}
			if s.senderFor(p.Author) == "" || s.NewPRsOnly && pr.Created.Before(s.Since) {
				if snap.excluded[p.Number] == "" {
					snap.excluded[p.Number] = "policy-excluded"
				}
				continue
			}
			if s.Lifecycle.Enabled && state.delivery(p.Number) == nil {
				continue
			}
			if jobs[p.Number] == nil {
				// Match confirm's evidence before spending the first review attempt.
				if err := s.detail(ctx, p.Number, snap); err != nil {
					snap.blocked[p.Number] = err
					snap.Pulls[p.Number] = p
				}
				continue
			}
			snap.Pulls[p.Number] = p
		}
		if cache, ok := ctx.Value(authorPageKey{}).(*authorPages); ok && cache.policy == s.Policy || len(prs) < 100 {
			break
		}
	}
	// The open list omits closed PRs. Confirm absence with a detail read
	// before retiring a subscription, never from a partial inventory.
	if state.native != nil {
		interests := map[int]bool{}
		for n := range state.ReviewSessions {
			interests[n] = state.nativeDetailInterest(n)
		}
		for _, receipt := range state.Receipts {
			interests[receipt.PR] = interests[receipt.PR] || state.nativeDetailInterest(receipt.PR)
		}
		for n, interested := range interests {
			if !interested || snap.details[n] || snap.blocked[n] != nil {
				continue
			}
			if _, err := s.pullFact(ctx, n, snap); err != nil {
				snap.blocked[n] = err
			}
		}
	}
	for n, j := range jobs {
		if state.native != nil && state.nativePR(n) && !j.pendingPublication() {
			continue
		}
		if j.Phase == "retired" && (s.Lifecycle.Enabled || !snap.Pulls[n].Assigned) {
			continue
		}
		if !snap.details[n] {
			if err := s.detail(ctx, n, snap); err != nil {
				snap.blocked[n] = err
				if !snap.details[n] {
					snap.Pulls[n] = j.Pull
				}
				continue
			}
		}
		if snap.blocked[n] != nil {
			continue
		}
		p := snap.Pulls[n]
		if j.Phase == "publishing" {
			if err := s.reviews(ctx, p, snap); err != nil {
				snap.blocked[n] = err
			}
		}
	}
	verified := map[int64]error{}
	for _, work := range state.feed.pendingScheduledObjects(s.Repo, wake.PR) {
		n := work.Item.Number
		if snap.blocked[n] != nil {
			continue
		}
		meta, seen := verified[work.Item.RepositoryID]
		if !seen {
			meta = s.verifyWakeRepository(ctx, work)
			verified[work.Item.RepositoryID] = meta
		}
		if meta != nil {
			snap.blocked[n] = meta
			continue
		}
		if !snap.details[n] {
			if _, err := s.pullFact(ctx, n, snap); err != nil {
				snap.blocked[n] = err
				continue
			}
		}
		snap.wakeReady[n] = true
	}
	if slackErr != nil {
		return snap, slackErr
	}
	if err := s.routeSlack(ctx, state, snap); err != nil {
		return snap, err
	}
	for id, r := range snap.Requests {
		p := snap.Pulls[r.PR]
		if snap.blocked[r.PR] != nil || !p.Open || !p.Assigned || s.senderFor(p.Author) != r.Actor || p.Head != r.Head {
			delete(snap.Requests, id)
		}
	}
	return snap, nil
}

func (s service) detail(ctx context.Context, n int, snap Snapshot) error {
	pr, err := s.pullFact(ctx, n, snap)
	if err != nil {
		return err
	}
	p := snap.Pulls[n]
	if s.secondary && s.NewPRsOnly {
		if pr.Created.IsZero() {
			return unavailable
		}
		if pr.Created.Before(s.Since) {
			p.Assigned = false
			snap.excluded[n] = "policy-excluded"
		}
	}
	if p.Open && p.Assigned && s.senderFor(p.Author) != "" {
		s.Author = p.Author
		reply, err := s.discussion(ctx, n, p.Head)
		if err != nil {
			return err
		}
		if reply.ID > 0 {
			p.ReplyID = reply.ID
			p.ReplyKey = key(reply.Body)
		}
	}
	snap.Pulls[n] = p

	return nil
}

func (s service) post(ctx context.Context, id, thread, text string) error {
	return s.send(ctx, id, thread, text, nil)
}
func (s service) send(ctx context.Context, id, thread, text string, root *string) error {
	in := map[string]string{"channel": s.Channel, "text": text + " [olympus:" + id + "]"}
	if thread != "" {
		in["thread_ts"] = thread
	}
	var resp struct {
		OK          bool
		Channel, Ts string
	}
	if err := s.api(ctx, s.bot, slack+"chat.postMessage", in, &resp); err != nil {
		return err
	}
	if !resp.OK || resp.Channel != s.Channel || !stamp.MatchString(resp.Ts) {
		return unavailable
	}
	if root != nil {
		*root = resp.Ts
	}
	return nil
}
func (s service) publish(ctx context.Context, j Job, r result) error {
	in := map[string]string{"commit_id": j.Head, "event": r.Verdict, "body": reviewBody(j, r)}
	var resp struct{ ID int64 }
	if err := s.api(ctx, s.github, fmt.Sprintf("%s/%d/reviews", s.pulls(), j.Number), in, &resp); err != nil {
		return err
	}
	if resp.ID <= 0 {
		return unavailable
	}
	return nil
}
