package supervisor

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Operator enrollment is separate from permission to converse. Only a
// directed loop request can follow revisions without the author's ping.
func (c *reviewEnrollment) operatorPing(p Policy, msg message) int {
	if c == nil || p.secondary || msg.User == "" || msg.User != c.Operator.Bot || !addressed(msg, p.Bot) || !slackTime(msg.Ts).After(slackTime(c.Since)) {
		return 0
	}
	text, ok := strings.CutPrefix(msg.Text, "<@"+p.Bot+"> ")
	if !ok {
		return 0
	}
	for _, prefix := range []string{"please re-enter the reviewer loop for ", "please enter the reviewer loop for ", "resume review "} {
		if len(text) < len(prefix) || !strings.EqualFold(text[:len(prefix)], prefix) {
			continue
		}
		rest := strings.Fields(text[len(prefix):])
		if len(rest) == 0 || strings.Contains(strings.Join(rest[1:], " "), "://") || strings.Contains(strings.Join(rest[1:], " "), "#") {
			return 0
		}
		ref := strings.TrimRight(rest[0], ".!")
		if strings.HasPrefix(ref, "<") && strings.HasSuffix(ref, ">") {
			ref = ref[1 : len(ref)-1]
		}
		n, err := strconv.Atoi(strings.TrimPrefix(ref[strings.LastIndex(ref, "/")+1:], "#"))
		if err == nil && n > 0 && (ref == p.url(n) || ref == "#"+strconv.Itoa(n)) {
			return n
		}
	}
	return 0
}

func (c *reviewEnrollment) replay(m *Mention) bool {
	return c != nil && c.RecoverMention != "" && c.RecoverMention == m.Request && m.Phase == "complete" && m.Routing != "" && (m.Verdict == "HANDOFF" || m.Verdict == "REVIEW") && m.Actor == c.Operator.Bot && m.Digest != ""
}

func operatorHeader(body, login string) bool {
	lines := strings.SplitN(body, "\n", 5)
	found := false
	for _, line := range lines[:min(4, len(lines))] {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Operator:") {
			if found || line != "Operator: @"+strings.TrimSuffix(login, "[bot]") {
				return false
			}
			found = true
		}
	}
	return found
}

func (e *engine) routeLoop(ctx context.Context, s service, m *Mention, msg message) (bool, error) {
	n := e.native.operatorPing(s.Policy, msg)
	if n == 0 {
		return false, nil
	}
	var pr remotePR
	if err := s.api(ctx, s.github, fmt.Sprintf("%s/%d", s.pulls(), n), nil, &pr); err != nil {
		return false, err
	}
	p, err := s.convert(pr)
	if err != nil || p.Number != n || pr.ChangedFiles == nil {
		return false, unavailable
	}
	if !p.Open || !p.Assigned || p.Empty || s.senderFor(p.Author) == "" || !operatorHeader(pr.Body, e.native.Operator.Login) {
		return false, nil
	}
	m.Routing = ""
	id := s.Workspace + "/" + s.Channel + "/" + m.Request
	if e.Receipts == nil {
		e.Receipts = map[string]Receipt{}
	}
	e.Receipts[id] = Receipt{ID: id, PR: n, Actor: m.Actor, Thread: m.Thread, Seen: e.now().UTC()}
	m.Operator = e.native.Operator.Login
	m.Phase, m.Verdict = "complete", "REVIEW"
	return true, e.save()
}

func currentDecision(rows []feedback, reviewer, head string) string {
	var id int64
	var decision string
	for _, r := range rows {
		if r.User.Login == reviewer && r.Commit == head && (r.State == "APPROVED" || r.State == "CHANGES_REQUESTED") && r.ID >= id {
			id, decision = r.ID, r.State
		}
	}
	return decision
}
