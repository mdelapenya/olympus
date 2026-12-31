package supervisor

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

type slackWorkTarget struct {
	repo, kind string
	number     int
}

var (
	slackLink        = regexp.MustCompile(`<(https://github\.com/[^|>]+)(?:\|[^>]*)?>`)
	slackWorkLink    = regexp.MustCompile(`https://github\.com/([a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+)/(pull|issues)/([1-9][0-9]*)\b(?:/[^[:space:]<>]*|[?#][^[:space:]<>]*)?`)
	slackWorkHash    = regexp.MustCompile(`(?i)(?:\b(pull request|pr|issue|review)\s+|(?:^|[[:space:](]))#([1-9][0-9]*)\b`)
	slackReviewAsk   = regexp.MustCompile(`(?i)^(?:please\s+)?(?:(?:could|can|would|will)\s+you\s+(?:please\s+)?review|review)\b`)
	slackReviewProse = regexp.MustCompile(`(?i)^(?:(?:could|can|would|will)\s+you\s+(?:please\s+)?)?(?:please\s+)?review\s+(?:(?:the\s+)?(?:changes|code)\s+(?:in|on|for)\s+)?(?:pr\s+|pull request\s+)?`)
	slackReviewPin   = regexp.MustCompile(`(?i)^(?:(?:at(?:\s+(?:commit|sha))?|commit|sha|on\s+commit)\s+(\S+)|([0-9a-f]{7,})\b)`)
	slackBareReview  = regexp.MustCompile(`^#([1-9][0-9]*)\b`)
)

// Use the original message for evidence. Slack's link label is only display text.
func slackWorkTargets(text, primary string) []slackWorkTarget {
	text = slackLink.ReplaceAllString(text, "$1")
	var targets []slackWorkTarget
	add := func(repo, kind, value string) {
		n, err := strconv.Atoi(value)
		if err != nil {
			n = -1
		}
		for i, old := range targets {
			if strings.EqualFold(old.repo, repo) && old.number == n && (old.kind == kind || old.kind == "" || kind == "") {
				if old.kind == "" {
					targets[i].kind = kind
				}
				return
			}
		}
		targets = append(targets, slackWorkTarget{repo, kind, n})
	}
	for _, m := range slackWorkLink.FindAllStringSubmatch(text, -1) {
		add(m[1], m[2], m[3])
	}
	for _, m := range slackWorkHash.FindAllStringSubmatch(slackWorkLink.ReplaceAllString(text, " "), -1) {
		kind := ""
		switch strings.ToLower(m[1]) {
		case "issue":
			kind = "issues"
		case "pr", "pull request", "review":
			kind = "pull"
		}
		add(primary, kind, m[2])
	}
	return targets
}

func slackDirectedBody(text, bot string) (string, bool) {
	fields := strings.Fields(text)
	found := false
	for len(fields) > 0 && slackRecipient.MatchString(fields[0]) {
		found = found || strings.TrimSuffix(fields[0], ",") == "<@"+bot+">"
		fields = fields[1:]
	}
	body := strings.Join(fields, " ")
	return body, found && !strings.Contains(body, "<@")
}

func (p Policy) naturalReview(body string) (int, string, bool) {
	if !slackReviewAsk.MatchString(body) {
		return 0, "", false
	}
	body = slackLink.ReplaceAllString(body, "$1")
	lead := slackReviewProse.FindStringIndex(body)
	if lead == nil {
		return 0, "", false
	}
	rest := body[lead[1]:]
	n, targetEnd := p.naturalReviewTarget(rest)
	if n <= 0 {
		return 0, "", false
	}
	tail := strings.TrimSpace(rest[targetEnd:])
	pin := ""
	if m := slackReviewPin.FindStringSubmatchIndex(tail); m != nil && !strings.HasPrefix(strings.ToLower(tail), "at your convenience") {
		start, end := m[2], m[3]
		if start < 0 {
			start, end = m[4], m[5]
		}
		pin = strings.ToLower(strings.TrimRight(tail[start:end], ".,;:!?"))
		if !sha.MatchString(pin) {
			return 0, "", false
		}
		tail = strings.TrimSpace(tail[m[1]:])
	}
	// A bare second number is contextual only following a sentence boundary,
	// and a second qualified PR or an extra pin is always ambiguous.
	if otherReview.MatchString(tail) || strings.Contains(strings.ToLower(tail), "to:") {
		return 0, "", false
	}
	for _, target := range slackWorkTargets(tail, p.Repo) {
		if target.kind == "pull" || target.repo != p.Repo || target.kind == "" && !strings.HasPrefix(tail, ".") {
			return 0, "", false
		}
	}
	if tail != "" && !strings.ContainsAny(tail[:1], ".,;:!?") && !strings.Contains(tail, " ") {
		return 0, "", false
	}
	return n, pin, true
}

func (p Policy) naturalReviewTarget(rest string) (int, int) {
	if index := slackWorkLink.FindStringSubmatchIndex(rest); index != nil && index[0] == 0 && rest[index[4]:index[5]] == "pull" {
		n, err := strconv.Atoi(rest[index[6]:index[7]])
		if err == nil && n > 0 && rest[:index[1]] == p.url(n) {
			return n, index[1]
		}
	}
	if index := slackBareReview.FindStringSubmatchIndex(rest); !p.secondary && index != nil {
		n, err := strconv.Atoi(rest[index[2]:index[3]])
		if err == nil && (index[1] == len(rest) || strings.ContainsAny(rest[index[1]:index[1]+1], " .,;:!?")) {
			return n, index[1]
		}
	}
	return 0, 0
}

// Association is descriptive until a role-specific verifier admits it.
func slackAssociation(p Policy, input message) (slackWorkTarget, string) {
	targets := slackWorkTargets(input.Text, p.Repo)
	if len(targets) > 1 {
		return slackWorkTarget{}, "review-association-ambiguous"
	}
	if len(targets) == 1 {
		return targets[0], ""
	}
	if body, addressed := slackDirectedBody(input.Text, p.Bot); addressed && slackReviewAsk.MatchString(body) {
		return slackWorkTarget{}, "review-association-missing"
	}
	return slackWorkTarget{}, ""
}

func (m *Mention) setSlackTarget(target slackWorkTarget) {
	m.Subject, m.SubjectRepo, m.SubjectKind = target.number, target.repo, target.kind
}

func slackMentionRevision(p Policy, input message) string {
	source := slackSource(p, input)
	return fmt.Sprintf("%x", slackReviewEvent(assignment.MemberKey{}, source).Revision)
}

func (m *Mention) matchesSlack(p Policy, input message) bool {
	return input.Ts == m.Request && rootOf(input) == m.Thread && input.User == m.Actor && addressed(input, p.Bot) &&
		(m.Digest == "" || m.Digest == key(input.User, input.Text)) &&
		(m.SourceRevision == "" || m.SourceRevision == slackMentionRevision(p, input))
}

func (e *engine) ignoreSlack(m *Mention, reason string) error {
	m.Phase, m.Routing = "retired", reason
	return e.save()
}

func (e *engine) unboundSlackReason(target slackWorkTarget, reason string) string {
	if reason != "" {
		return reason
	}
	if target.kind != "issues" && target.number > 0 {
		reviews, jobs := e.ReviewSessions, e.Jobs
		if target.repo != e.Policy.Repo {
			reviews, jobs = nil, nil
			if repo := e.Repositories[target.repo]; repo != nil {
				reviews, jobs = repo.ReviewSessions, repo.Jobs
			}
		}
		if !reviews[target.number].RetiredAt.IsZero() {
			return "review-retired"
		}
		if j := jobs[target.number]; j != nil && (j.Revoked || j.Phase == "retired") {
			return "review-retired"
		}
	}
	return "work-association-unverified"
}

func (e *engine) slackReviewFenced(repo string, receipt Receipt) bool {
	if repo == e.Policy.Repo {
		return !e.freshReviewRequest(receipt)
	}
	if state := e.Repositories[repo]; state != nil {
		j := Journal{Policy: e.routes[repo], Jobs: state.Jobs, ReviewSessions: state.ReviewSessions}
		return !j.freshReviewRequest(receipt)
	}
	return false
}
