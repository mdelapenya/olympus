package reconmigration

import (
	"bytes"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

const fixtureDelivery = "111111111111111111111111"
const fixtureAttempt = `{"Delivery":"111111111111111111111111","Envelope":"222222222222222222222222","State":"rejected-before-start","Boot":"","Native":"","PID":0}`

func TestLegacyAttemptIsNotSessionStatus(t *testing.T) {
	f := newFixture(t)
	f.memberFile("sessions/attempt-"+fixtureDelivery+".json", rawFixture(fixtureAttempt))
	snapshot := f.snapshot(t)
	c := mustProject(t, snapshot, f.pins())
	if hasReason(c.report, "invalid-session-checkpoint") {
		t.Fatalf("X11 attempt was decoded as SessionStatus: %+v", c.report)
	}
	if c.report.Counts.Attempts != 1 || importedMemberPaused(c, f) {
		t.Fatalf("durable rejection was not retained without a hold: %+v", c.report)
	}
	p, err := Prepare(snapshot, f.pins())
	if err != nil {
		t.Fatal(err)
	}
	files, err := p.LegacyFiles(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range files {
		if strings.HasSuffix(source.Path, "/attempt-"+fixtureDelivery+".json") && bytes.Equal(source.Data, []byte(fixtureAttempt)) {
			return
		}
	}
	t.Fatal("snapshot lost the exact checkpoint bytes")
}

func importedMemberPaused(c conversion, f *fixture) bool {
	member := reconstore.Member{Member: f.proof.Key.Member}
	return c.state.Records[member.Key()].Value.(reconstore.Member).Paused
}

// This is the X11 sessionTicket wire order with every optional field set.
// The envelope below was computed over ["native-attempt", <this ticket>].
const fixtureTicket = `{"SourceRevision":"source-v2","SourceDigest":"source-v1","Delivery":"111111111111111111111111","Anchor":"3.1","Alert":"3.2","Previous":"00000000-0000-0000-0000-000000000001","Discussion":"talk-v1","NewDiscussion":true,"Operator":"fixture-op","EventActor":"fixture-actor","CheckoutHead":"base-head","ThreadPR":31,"ThreadIssue":12,"AuthorPR":29,"Feedback":45,"Author":"fixture-author","Review":{"Repo":"example/fixture","Member":"fixture-reviewer","Role":"reviewer","Phase":"implementation","Workdir":"/fixture/review","TeamDir":"/fixture/team","Head":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Sender":"fixture-author-id","Request":"3.10","Since":"","Issue":12,"PR":31,"Resume":2,"Scope":"team"},"Assignment":"333333333333333333333333","Event":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Thread":"3.1","Resume":2}`
const fixtureEnvelope = "090ece950eff6349337c8dca"
const fixtureAssignment = "333333333333333333333333"
const fixtureBoot = "00000000-0000-0000-0000-000000000003"
const fixtureNative = "00000000-0000-0000-0000-000000000001"

func TestLegacyAttemptRecovery(t *testing.T) {
	for _, test := range []struct {
		name, state, status, changedField, reason, outcome string
		noTicket, detached                                 bool
	}{
		{name: "reserve with matching ticket", state: "reserved", outcome: "reserved"},
		{name: "reserve without ticket", state: "reserved", noTicket: true, reason: "unresolved-session-attempt"},
		{name: "definite rejection with stale ticket", state: "rejected-before-start", outcome: "rejected-before-start"},
		{name: "starting with terminal host status", state: "starting", status: "complete", reason: "unresolved-session-attempt"},
		{name: "local start with terminal host status", state: "local-started", status: "complete", reason: "unresolved-session-attempt"},
		{name: "running with terminal host status", state: "running", status: "waiting", outcome: "finished"},
		{name: "running with clean unparsed exit", state: "running", status: "interrupted", outcome: "finished"},
		{name: "running without verified host state", state: "running", reason: "unresolved-session-attempt"},
		{name: "running without ticket", state: "running", status: "complete", noTicket: true, reason: "unresolved-session-attempt"},
		{name: "finished with exact host status", state: "finished", status: "complete", outcome: "finished"},
		{name: "finished without matching host status", state: "finished", reason: "unresolved-session-attempt"},
		{name: "different delivery terminal", state: "running", status: "complete", changedField: "delivery", reason: "unresolved-session-attempt"},
		{name: "different event terminal", state: "running", status: "complete", changedField: "event", reason: "session-attempt-status-mismatch"},
		{name: "different checkout grant", state: "rejected-before-start", changedField: "scope", reason: "session-attempt-envelope-mismatch"},
		{name: "different source revision", state: "finished", status: "complete", changedField: "source", reason: "session-attempt-envelope-mismatch"},
		{name: "different boot terminal", state: "running", status: "complete", changedField: "boot", reason: "session-attempt-status-mismatch"},
		{name: "different native terminal", state: "finished", status: "complete", changedField: "native", reason: "session-attempt-status-mismatch"},
		{name: "nonterminal status", state: "running", status: "running", reason: "session-attempt-status-mismatch"},
		{name: "rejected but host was started", state: "rejected-before-start", status: "complete", reason: "session-attempt-status-mismatch"},
		{name: "path outside ticket scope", state: "rejected-before-start", detached: true, reason: "session-attempt-envelope-mismatch"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			ticket := fixtureTicket
			if test.changedField == "scope" {
				ticket = strings.Replace(ticket, `"Scope":"team"`, `"Scope":"local"`, 1)
			}
			if test.changedField == "source" {
				ticket = strings.Replace(ticket, `"SourceRevision":"source-v2"`, `"SourceRevision":"source-v3"`, 1)
			}
			if !test.noTicket {
				f.memberFile("session-ticket.json", rawFixture(ticket))
			}
			attempt := fixtureLocalAttempt(test.state)
			file := "sessions/attempt-" + attempt.Delivery + ".json"
			if test.detached {
				file = "nested/" + file
			}
			f.memberFile(file, attempt)
			if test.status != "" {
				status := f.journal.ThreadSessions[f.proof.Source.RootTS]
				status.Assignment, status.Delivery, status.Event = fixtureAssignment, fixtureDelivery, oldHead
				status.Boot, status.Session = fixtureBoot, fixtureNative
				status.State, status.UnparsedExit = test.status, test.status == "interrupted"
				switch test.changedField {
				case "delivery":
					status.Delivery = "999999999999999999999999"
				case "event":
					status.Event = "3.2"
				case "boot":
					status.Boot = fixtureNative
				case "native":
					status.Session = fixtureBoot
				}
				f.memberFile("sessions/"+status.Assignment+".json", status)
			}
			snapshot := f.snapshot(t)
			c := mustProject(t, snapshot, f.pins(f.proof))
			if importedMemberPaused(c, f) != (test.reason != "") || c.report.Counts.Attempts != 1 ||
				test.reason != "" && (!hasReason(c.report, test.reason) || len(c.state.ActiveSubscriptions()) != 0) ||
				len(c.state.Outbox()) != 0 || len(c.state.Assignments[f.proof.Key].Attempts) != 0 {
				t.Fatalf("unexpected migration disposition: %+v", c.report)
			}
			action := "legacy-session-attempt-" + test.outcome
			if test.reason != "" {
				action = "legacy-session-attempt-quarantined"
			}
			record := reconstore.Audit{Member: f.proof.Key.Member, ID: digest([]any{action, Source{Path: memberName + "/" + file, Member: memberName}})}
			if got, ok := c.state.Records[record.Key()].Value.(reconstore.Audit); !ok || got.Action != action {
				t.Fatalf("expected audit action %s", action)
			}
			if _, err := Prepare(snapshot, f.pins(f.proof)); err != nil {
				t.Fatalf("attempt projection is not a valid staging archive: %v", err)
			}
		})
	}
}

func fixtureLocalAttempt(state string) legacyAttempt {
	attempt := legacyAttempt{Delivery: fixtureDelivery, Envelope: fixtureEnvelope, State: state}
	switch state {
	case "starting":
		attempt.Boot = fixtureBoot
	case "local-started":
		attempt.Boot, attempt.PID = fixtureBoot, 789
	case "running", "finished":
		attempt.Boot, attempt.Native, attempt.PID = fixtureBoot, fixtureNative, 789
	}
	return attempt
}

func TestMalformedLegacyAttemptQuarantinesMember(t *testing.T) {
	for name, invalid := range map[string]rawFixture{
		"incomplete-json": `{"Delivery":`,
		"missing-field":   rawFixture(strings.Replace(fixtureAttempt, `,"PID":0`, "", 1)),
		"duplicate-field": rawFixture(strings.Replace(fixtureAttempt, `"PID":0`, `"PID":12,"PID":0`, 1)),
		"bad-envelope":    rawFixture(strings.Replace(fixtureAttempt, "222222222222222222222222", "x", 1)),
		"wrong-delivery":  rawFixture(strings.Replace(fixtureAttempt, fixtureDelivery, "999999999999999999999999", 1)),
		"invalid-state":   rawFixture(strings.Replace(fixtureAttempt, "rejected-before-start", "waiting", 1)),
		"contradiction":   rawFixture(strings.Replace(fixtureAttempt, `"PID":0`, `"PID":12`, 1)),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.memberFile("sessions/attempt-"+fixtureDelivery+".json", invalid)
			c := mustProject(t, f.snapshot(t), f.pins(f.proof))
			if !hasReason(c.report, "invalid-session-attempt") || hasReason(c.report, "invalid-session-checkpoint") ||
				c.report.Counts.Attempts != 0 || !importedMemberPaused(c, f) || len(c.state.ActiveSubscriptions()) != 0 ||
				len(c.state.Outbox()) != 0 {
				t.Fatalf("malformed checkpoint did not fail closed: %+v", c.report)
			}
		})
	}
}

func TestFrozenLegacyAttemptsKeepSeparateDeliveryEvidence(t *testing.T) {
	f := newFixture(t)
	older := fixtureLocalAttempt("finished")
	older.Delivery = "222222222222222222222222"
	rejected := fixtureLocalAttempt("rejected-before-start")
	f.memberFile("session-ticket.json", rawFixture(fixtureTicket))
	for _, attempt := range []legacyAttempt{older, rejected} {
		f.memberFile("sessions/attempt-"+attempt.Delivery+".json", attempt)
	}
	snapshot := f.snapshot(t)
	c := mustProject(t, snapshot, f.pins())
	if c.report.Counts.Attempts != 2 || c.report.Counts.Sessions != 2 || importedMemberPaused(c, f) {
		t.Fatalf("historical finish was collapsed into the current rejection: %+v", c.report)
	}
	first, err := Prepare(snapshot, f.pins())
	if err != nil {
		t.Fatal(err)
	}
	second, err := Prepare(snapshot, f.pins())
	if err != nil || !bytes.Equal(first.archive, second.archive) {
		t.Fatalf("repeated import changed attempt evidence: %v", err)
	}
	for _, attempt := range []legacyAttempt{older, rejected} {
		action := "legacy-session-attempt-" + attempt.State
		scope := Source{Path: memberName + "/sessions/attempt-" + attempt.Delivery + ".json", Member: memberName}
		record := reconstore.Audit{Member: f.proof.Key.Member, ID: digest([]any{action, scope})}
		audit, ok := c.state.Records[record.Key()].Value.(reconstore.Audit)
		if !ok || audit.Evidence == ([32]byte{}) || audit.Action != action {
			t.Fatalf("missing evidence for exact %s delivery", attempt.State)
		}
	}
}

func TestDuplicateLegacyAttemptQuarantinesMember(t *testing.T) {
	f := newFixture(t)
	f.memberFile("sessions/attempt-"+fixtureDelivery+".json", rawFixture(fixtureAttempt))
	f.memberFile("other/sessions/attempt-"+fixtureDelivery+".json", rawFixture(fixtureAttempt))
	c := mustProject(t, f.snapshot(t), f.pins(f.proof))
	if !hasReason(c.report, "ambiguous-session-attempt") || !importedMemberPaused(c, f) ||
		len(c.state.ActiveSubscriptions()) != 0 || len(c.state.Outbox()) != 0 {
		t.Fatalf("deduplication cleared a conflicting receipt: %+v", c.report)
	}
	for _, row := range c.state.Records {
		if audit, ok := row.Value.(reconstore.Audit); ok && audit.Action == "legacy-session-attempt-rejected-before-start" {
			t.Fatal("duplicate receipt was marked as a verified rejection")
		}
	}
}

func TestLegacySessionTicketWithoutX11Attempt(t *testing.T) {
	f := newFixture(t)
	status := f.journal.ThreadSessions[f.proof.Source.RootTS]
	status.Assignment, status.State = fixtureAssignment, "launch-failed"
	f.memberFile("sessions/"+status.Assignment+".json", status)
	f.memberFile("session-ticket.json", legacyTicket{Assignment: status.Assignment, Event: status.Event, Thread: f.proof.Source.RootTS})
	c := mustProject(t, f.snapshot(t), f.pins())
	if importedMemberPaused(c, f) || hasReason(c.report, "unresolved-session-ticket") {
		t.Fatalf("legacy launch-failed disposition was lost: %+v", c.report)
	}

	f.memberFile("session-ticket.json", legacyTicket{Assignment: status.Assignment, Event: "3.2", Thread: f.proof.Source.RootTS})
	c = mustProject(t, f.snapshot(t), f.pins())
	if !importedMemberPaused(c, f) || !hasReason(c.report, "unresolved-session-ticket") {
		t.Fatalf("unmatched legacy ticket was not quarantined: %+v", c.report)
	}
}
