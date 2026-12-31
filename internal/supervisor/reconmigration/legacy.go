package reconmigration

import (
	"encoding/json"
	"path"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/wake"
)

// The v1 journal and private control files use Go field names on the wire.
// Only fields used by migration are decoded here. The snapshot retains the
// complete original files, including values without a typed successor.
type legacyPolicy struct {
	Handle, Repo, Workspace, Channel, Author, Sender, Reviewer, Bot, Chief string
	SandboxID, Runtime, Role                                               string
	Since                                                                  time.Time
	GuestAPI                                                               bool
	AdditionalAuthors                                                      [8]legacyPeer
}

type legacyPeer struct{ Login, Bot string }

type legacyMentionPolicy struct {
	Since   string
	Senders []string
}

type legacyNativePolicy struct {
	Member, Repo, Since, RecoverReview, EventsSince string
	Repositories                                    map[string]string
}

type legacyReceipt struct {
	ID, Thread, Actor, Head, Coverage, Disposition string
	PR                                             int
	Seen                                           time.Time
}

type legacyJob struct {
	Number, Generation, Attempts                                       int
	Thread, Request, Bead, Execution, Phase, Head, Base, Link, Verdict string
	ExpectedVerdict, PublicationDigest                                 string
	RetiredAt                                                          time.Time
	Revoked, ReviewInterrupted                                         bool
}

type legacyMention struct {
	legacyJob
	Actor, Digest, Anchor, Owner, Operator, Routing string
	SubjectRepo, SubjectKind                        string
	Subject                                         int
}

type legacySession struct {
	Assignment, State, Session, Event, Boot, Delivery string
	Turns, PR, Issue                                  int
	Started, Updated, RevokedAt                       time.Time
	UnparsedExit                                      bool
}

type legacyReview struct {
	RetiredAt               time.Time
	Previous, Request, Head string
	Status                  legacySession
}

type legacyReviews struct {
	Grant          string
	Receipts       map[string]legacyReceipt
	Jobs           map[int]*legacyJob
	ReviewSessions map[int]legacyReview
	Writes         map[string]string
}

type legacyCursor struct {
	Latest, Through string
	Count, Seen     int
	Checked         time.Time
}

type legacyBacklog struct {
	Latest         string
	Threads, Retry []string
}

type legacyHealth struct {
	Reason, Operation string
	Identity          bool
	Failures          int
	RetryAt           time.Time
}

type legacyPlan struct {
	legacyJob
	Issue                            int
	Grant, Comment, Digest, Response string
}

type legacyIssue struct {
	ID, Phase, Reason, Head, Feedback, Merge string
	Issue, PR, Round, Attempts               int
	Authorization                            int64
}

type legacyRun struct {
	Execution, Head, Outcome string
	Started, Ended           time.Time
}

type legacyJournal struct {
	legacyReviews
	Version, Runs, AuthorPR         int
	Policy                          legacyPolicy
	AuthorAssignment, InboxRevision string
	ThreadSessions                  map[string]legacySession
	SessionRequests                 map[string]string
	Mentions                        map[string]*legacyMention
	Implementations                 map[int]*legacyJob
	Repositories                    map[string]*legacyReviews
	Providers                       map[string]legacyHealth
	Plans                           map[string]*legacyPlan
	Issues                          map[int]*legacyIssue
	History                         []legacyRun
	ReplyCursors                    map[string]legacyCursor
	MentionBacklog, Backlog         legacyBacklog
}

type legacyChannel struct {
	Version    int
	Reader     string
	Incomplete bool
	Backlog    legacyBacklog
	Replies    map[string]legacyCursor
	Pending    map[string]map[string]struct{ Thread, Actor, Via, Digest string }
}

type legacyRelay struct {
	Version int
	Epoch   string
	High    map[string]int64
	Pending map[string]struct {
		Epoch, Member, Repository string
		Item                      wake.Item
		Deferred                  time.Time
		Scheduled                 bool
	}
	Usage map[int64]struct {
		Requests []time.Time
		RetryAt  time.Time
	}
}

func sourceKind(name string) string {
	switch path.Base(name) {
	case "journal.json":
		return "journal"
	case "policy.json":
		return "policy"
	case "mentions.json":
		return "mention-policy"
	case "review-sessions.json":
		return "native-policy"
	case "review-repositories.json":
		return "repository-policy"
	case "session-ticket.json":
		return "ticket"
	case "session.json", "assignment.json", "author-handoff.json":
		return "handoff"
	case "dispatch.json":
		return "dispatch"
	case "retry.json", "slack-retry.json":
		return "retry"
	case "paused", "pause-author", "pause-reviewer", "drain":
		return "control"
	case "github-inbox.json":
		return "relay"
	case "github-wake.json":
		return "relay-policy"
	case "daemon.json":
		return "roster"
	}
	base := path.Base(name)
	switch {
	case strings.HasPrefix(base, "channel-") && strings.HasSuffix(base, ".json"):
		return "channel"
	case strings.HasPrefix(base, "turn-") && strings.HasSuffix(base, ".json"):
		return "plan-turn"
	case path.Base(path.Dir(name)) == "sessions" && strings.HasPrefix(base, "attempt-") && strings.HasSuffix(base, ".json"):
		return "session-attempt"
	case path.Base(path.Dir(name)) == "sessions" && strings.HasSuffix(base, ".summary.json"):
		return "result"
	case path.Base(path.Dir(name)) == "sessions" && strings.HasSuffix(base, ".json"):
		return "session"
	case path.Base(path.Dir(name)) == "implementations" && strings.HasSuffix(base, ".json"):
		return "result"
	}
	return ""
}

func sourceVersion(source Source, data []byte) int {
	switch sourceKind(source.Path) {
	case "journal", "channel", "relay":
		var header struct{ Version int }
		if json.Unmarshal(data, &header) == nil {
			return header.Version
		}
		return 0
	}
	return 1 // Known unversioned v1 companion file.
}
