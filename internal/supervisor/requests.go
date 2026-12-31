package supervisor

import (
	"sort"
	"strings"
	"time"
)

// The mention checkpoint acknowledges delivery only. A receipt remains
// independently visible even when the provider never creates a job.
type RequestStatus struct {
	Repo                                string `json:",omitempty"`
	PR                                  int
	Reference, State, Action, Execution string
	AgeSeconds                          int64
}

var actions = map[string]string{
	"reviewed":        "Check the native review on GitHub",
	"pending":         "Await assignment and live request verification",
	"policy-excluded": "Check enrollment cutoff and allowed author",
	"reassigned":      "Check current reviewer assignment",
	"blocked":         "Check provider health, claim and worker checkpoint before retrying",
	"accepted":        "Follow the linked execution",
	"confirmed":       "Review and notification verified",
	"preparing":       "Await worker readiness",
	"stale":           "Request a new ping for the current revision",
}

func (j *Journal) classify(s Snapshot) {
	for id, r := range j.Receipts {
		p, ok := s.Pulls[r.PR]
		switch {
		case s.blocked[r.PR] != nil:
			r.Disposition = "blocked"
		case s.excluded[r.PR] != "":
			r.Disposition = s.excluded[r.PR]
		case !ok || !p.Open || !p.Assigned:
			r.Disposition = "reassigned"
		case r.Actor != j.Policy.senderFor(p.Author):
			r.Disposition = "policy-excluded"
		case r.Head != "" && p.Head != r.Head || !j.Jobs[r.PR].freshRequest(r):
			r.Disposition = "stale"
		case s.Requests[id].ID == "":
			r.Disposition = "blocked"
		default:
			r.Disposition = "pending"
		}
		j.Receipts[id] = r
	}
}
func (j *Journal) requests(now time.Time) []RequestStatus {
	var list []RequestStatus
	for repo, st := range j.Repositories {
		if st == nil {
			continue
		}
		child := Journal{Receipts: st.Receipts, Jobs: st.Jobs, ReviewSessions: st.ReviewSessions}
		for _, r := range child.requests(now) {
			r.Repo = repo
			list = append(list, r)
		}
	}
	for id, r := range j.Receipts {
		q := RequestStatus{Repo: j.Policy.Repo, PR: r.PR, Reference: key(id), State: r.Disposition}
		if !r.Seen.IsZero() {
			q.AgeSeconds = max(0, int64(now.Sub(r.Seen).Seconds()))
		}
		if actions[q.State] == "" {
			q.State = "pending"
		}
		if job := j.Jobs[r.PR]; job != nil && (job.Request == id || r.Coverage != "" && r.Coverage == job.Execution) {
			q.Execution = job.Execution
			switch job.Phase {
			case "retired":
				q.State = "reassigned"
			case "complete":
				q.State = "confirmed"
			case "starting":
				q.State = "preparing"
				if job.PreparationFailure != "" || job.Preparations >= 3 {
					q.State = "blocked"
				}
			case "running", "publishing", "verified":
				q.State = "accepted"
				if job.Phase == "running" && job.ReviewInterrupted {
					q.State = "blocked"
				}
			}
		}
		if v, ok := j.ReviewSessions[r.PR]; ok && v.Request == id {
			q.Execution = v.Status.Assignment
			q.State = "accepted"
			switch v.Status.State {
			case "":
				q.State = "preparing"
			case "blocked", "interrupted", "launch-failed":
				q.State = "blocked"
			case "complete":
				q.State = "reviewed"
			}
		}
		if at := j.ReviewSessions[r.PR].RetiredAt; !at.IsZero() && !slackTime(id[strings.LastIndexByte(id, '/')+1:]).After(at) {
			q.State = "reassigned"
		}
		q.Action = actions[q.State]
		list = append(list, q)
	}
	sort.Slice(list, func(i, k int) bool {
		a, b := list[i], list[k]
		if (a.State == "confirmed") != (b.State == "confirmed") {
			return b.State == "confirmed"
		}
		if a.AgeSeconds == b.AgeSeconds {
			return a.Reference < b.Reference
		}
		return a.AgeSeconds > b.AgeSeconds
	})
	return list
}
