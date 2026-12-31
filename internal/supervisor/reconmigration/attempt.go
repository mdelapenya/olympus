package reconmigration

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"path"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

// The field order and tags mirror supervisor.sessionTicket and SessionGrant.
// The legacy native-attempt hash encodes this entire typed ticket.
type legacyTicket struct {
	SourceRevision            string             `json:",omitempty"`
	SourceDigest              string             `json:",omitempty"`
	Delivery                  string             `json:",omitempty"`
	Anchor                    string             `json:",omitempty"`
	Alert                     string             `json:",omitempty"`
	Previous                  string             `json:",omitempty"`
	Discussion                string             `json:",omitempty"`
	NewDiscussion             bool               `json:",omitempty"`
	Operator                  string             `json:",omitempty"`
	EventActor                string             `json:",omitempty"`
	CheckoutHead              string             `json:",omitempty"`
	ThreadPR, ThreadIssue     int                `json:",omitempty"`
	AuthorPR                  int                `json:",omitempty"`
	Feedback                  int64              `json:",omitempty"`
	Author                    string             `json:",omitempty"`
	Review                    *legacyTicketGrant `json:",omitempty"`
	Assignment, Event, Thread string
	Resume                    int
}

type legacyTicketGrant struct {
	Repo, Member, Role, Phase, Workdir, TeamDir, Head, Sender, Request, Since string
	Issue, PR, Resume                                                         int
	Scope                                                                     string
}

type legacyAttempt struct {
	Delivery, Envelope, State string
	Boot, Native              string
	PID                       int
}

type sessionEvidence struct {
	legacySession
	file      sourceFile
	ambiguous bool
}

func (c *conversion) sessions(m *memberFiles) {
	byDelivery := map[string]sessionEvidence{}
	for _, file := range m.files["session"] {
		var status legacySession
		if !decode(file, &status) || status.Assignment == "" || path.Base(file.Path) != status.Assignment+".json" {
			c.holdSession(m, file.Source, "invalid-session-checkpoint")
			continue
		}
		if _, exists := m.sessions[status.Assignment]; exists {
			c.holdSession(m, file.Source, "ambiguous-session-checkpoint")
			continue
		}
		m.sessions[status.Assignment] = status
		c.report.Counts.Sessions++
		if status.Delivery != "" {
			byDelivery[status.Delivery] = sessionEvidence{status, file, byDelivery[status.Delivery].file.Path != ""}
		}
		if sessionUncertain(status) {
			c.holdSession(m, file.Source, "uncertain-execution")
		}
	}

	var ticket legacyTicket
	var ticketFile sourceFile
	if c.readSingleton(m, "ticket", &ticket) {
		ticketFile = m.files["ticket"][0]
	}
	attempts := m.files["session-attempt"]
	byAttempt := map[string]int{}
	for _, file := range attempts {
		byAttempt[path.Base(file.Path)]++
	}
	ticketHasAttempt := false
	for _, file := range attempts {
		matchesTicket := ticketFile.Path != "" && path.Base(file.Path) == "attempt-"+ticket.Delivery+".json"
		ticketHasAttempt = ticketHasAttempt || matchesTicket
		var attempt legacyAttempt
		if !readLegacyAttempt(file, &attempt) || !attempt.valid(file.Path) {
			c.holdSession(m, file.Source, "invalid-session-attempt")
			c.audit(m.member, "legacy-session-attempt-quarantined", file.Source, file.Digest)
			continue
		}
		c.report.Counts.Attempts++
		if byAttempt[path.Base(file.Path)] > 1 {
			c.holdSession(m, file.Source, "ambiguous-session-attempt")
			c.audit(m.member, "legacy-session-attempt-quarantined", file.Source, file.Digest)
			continue
		}
		status := byDelivery[attempt.Delivery]
		var linkedTicket sourceFile
		if matchesTicket {
			linkedTicket = ticketFile
		}
		outcome, reason := attempt.outcome(file, status, ticket, linkedTicket)
		if reason != "" {
			c.holdSession(m, file.Source, reason)
		}
		// Record the per-delivery disposition in staging and leave all
		// original bytes in the manifest-bound snapshot for inspection.
		evidence := digest([]assignment.Digest{file.Digest, linkedTicket.Digest, status.file.Digest})
		c.audit(m.member, "legacy-session-attempt-"+outcome, file.Source, evidence)
	}
	if ticketFile.Path != "" && !ticketHasAttempt {
		status := m.sessions[ticket.Assignment]
		if ticket.Assignment == "" || ticket.Event == "" || status.Event != ticket.Event ||
			status.Delivery != ticket.Delivery || status.State != "launch-failed" {
			c.holdSession(m, ticketFile.Source, "unresolved-session-ticket")
		}
	}
}

func (c *conversion) holdSession(m *memberFiles, scope Source, reason string) {
	c.diagnostic(scope, reason)
	m.holdMember = true
}

func (a legacyAttempt) valid(name string) bool {
	if !hexID(a.Delivery, 24) || !hexID(a.Envelope, 24) || path.Base(name) != "attempt-"+a.Delivery+".json" {
		return false
	}
	switch a.State {
	case "reserved":
		return a.Boot == "" && a.Native == "" && a.PID == 0
	case "rejected-before-start":
		return (a.Boot == "" || legacyUUID(a.Boot)) && a.Native == "" && a.PID == 0
	case "starting":
		return legacyUUID(a.Boot) && a.Native == "" && a.PID == 0
	case "local-started":
		return legacyUUID(a.Boot) && a.Native == "" && a.PID > 0
	case "running", "finished":
		return legacyUUID(a.Boot) && legacyUUID(a.Native) && a.PID > 0
	default:
		return false
	}
}

func (t legacyTicket) matchesAttempt(file, ticketFile sourceFile, a legacyAttempt) bool {
	_, err := assignment.ParseSlackStamp(t.Thread)
	envelope := digest([]any{"native-attempt", t})
	return err == nil && hexID(t.Assignment, 24) && t.Event != "" && t.Resume >= 0 &&
		t.Delivery == a.Delivery && hex.EncodeToString(envelope[:12]) == a.Envelope &&
		path.Dir(file.Path) == path.Join(path.Dir(ticketFile.Path), "sessions")
}

func (s sessionEvidence) terminal(a legacyAttempt, t legacyTicket, linked bool) bool {
	if s.Session != a.Native || s.Boot != a.Boot || s.Started.IsZero() || s.Updated.Before(s.Started) ||
		linked && (s.Assignment != t.Assignment || s.Event != t.Event) {
		return false
	}
	return s.State == "complete" || s.State == "waiting" || s.State == "blocked" ||
		s.State == "interrupted" && s.UnparsedExit
}

func (a legacyAttempt) outcome(file sourceFile, status sessionEvidence, t legacyTicket, ticketFile sourceFile) (string, string) {
	linked := ticketFile.Path != ""
	if linked && !t.matchesAttempt(file, ticketFile, a) {
		return "quarantined", "session-attempt-envelope-mismatch"
	}
	hasStatus := status.file.Path != ""
	if status.ambiguous || hasStatus && path.Dir(status.file.Path) != path.Dir(file.Path) {
		return "quarantined", "session-attempt-status-mismatch"
	}
	switch a.State {
	case "reserved", "rejected-before-start":
		if hasStatus {
			return "quarantined", "session-attempt-status-mismatch"
		}
		// A rejected checkpoint is durable before the legacy runner
		// removes its ticket. A drained, matched reservation never started.
		if a.State == "rejected-before-start" || linked {
			return a.State, ""
		}
	case "finished", "running":
		if hasStatus {
			if !status.terminal(a, t, linked) {
				return "quarantined", "session-attempt-status-mismatch"
			}
			if a.State == "finished" || linked {
				return "finished", ""
			}
		}
		// A saved finished checkpoint is itself a durable terminal
		// receipt. The next delivery can replace both its ticket and
		// session status, leaving only this historical receipt.
		if a.State == "finished" && !linked {
			return "finished", ""
		}
	}
	return "quarantined", "unresolved-session-attempt"
}

// X11 writes all six fields, including zero values. Reject ambiguous fields
// before interpreting an exact receipt as evidence that execution ended.
func readLegacyAttempt(file sourceFile, attempt *legacyAttempt) bool {
	if !decode(file, attempt) {
		return false
	}
	fields := map[string]bool{"Delivery": true, "Envelope": true, "State": true, "Boot": true, "Native": true, "PID": true}
	decoder := json.NewDecoder(bytes.NewReader(file.Data))
	_, _ = decoder.Token() // The typed decode above establishes a JSON object.
	for decoder.More() {
		token, err := decoder.Token()
		field, ok := token.(string)
		var value json.RawMessage
		if err != nil || !ok || !fields[field] || decoder.Decode(&value) != nil || bytes.Equal(value, []byte("null")) {
			return false
		}
		delete(fields, field)
	}
	return len(fields) == 0
}
