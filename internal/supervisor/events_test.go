package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mdelapenya/olympus/internal/privatejson"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNativeThreadEvents(t *testing.T) {
	p, _ := sessionFixture()
	cfg := mentionConfig{Since: "5.0", Senders: []string{"U9"}}
	c := reviewEnrollment{Member: p.Handle, Repo: p.Repo, Root: "/review", TeamDir: "/team", Since: "9.0", EventsSince: "100.0", RecoverEvent: "90.7"}
	if c.accepts(p, "U9", "101.0") || c.accepts(p, p.Bot, "101.0") || c.accepts(p, p.Sender, "100.0") || !c.accepts(p, p.Sender, "90.7") || !c.accepts(p, p.Chief, "102.0") {
		t.Fatal("roster or time boundary")
	}
	root := message{User: p.Chief, Ts: "87.1", Text: "context"}
	ping := message{User: p.Sender, Ts: "90.7", Thread: root.Ts, Text: "<@U2> the remaining work is in the thread"}
	reply := message{User: p.Sender, Ts: "105.1", Thread: root.Ts, Text: "<@U2> any news?"}
	svc := service{Policy: p, reader: "guest", bot: "guest", github: "guest", client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		var messages []message
		switch req.URL.Path {
		case "/api/conversations.history":
			messages = []message{root}
		case "/api/conversations.replies":
			messages = []message{root, ping, reply}
		default:
			t.Fatal(req.URL.Path)
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "messages": messages})
		return response(string(b)), nil
	})}}
	f := setup()
	e := f.restart()
	e.Policy = p
	e.native = &c
	id := key("mention", p.Workspace, p.Channel, p.Bot, ping.Ts)
	m := &Mention{Job: Job{Request: ping.Ts, Thread: root.Ts, Execution: id, Phase: "complete", Verdict: "ANSWER"}, Digest: key(ping.User, ping.Text), Actor: ping.User}
	e.Mentions = map[string]*Mention{ping.Ts: m}
	e.Writes[key(id, "reply")] = "sent"
	var box inbox
	if err := json.Unmarshal([]byte(`{"Refs":[{"Channel":"C1","Ts":"105.1","User":"U1","Thread":"87.1"}]}`), &box); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := e.receive(t.Context(), svc, cfg, box); err != nil {
			t.Fatal(err)
		}
	}
	if len(e.Mentions) != 2 || m.Phase != "event" || e.Mentions[reply.Ts].Phase != "event" || len(f.events) > 0 || strings.Contains(string(f.disk), "remaining work") {
		t.Fatal(e.Mentions, f.events)
	}
	dir := t.TempDir()
	write := func(name string, v any) {
		t.Helper()
		if err := privatejson.Write(filepath.Join(dir, name), v, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("mentions.json", cfg)
	write("review-sessions.json", c)
	ticket := sessionTicket{EventActor: ping.User, Event: ping.Ts, Thread: root.Ts}
	g, err := eventGrant(dir, p, ticket)
	if err != nil || g.id(p) == c.eventGrant(p, "88.1").id(p) {
		t.Fatal(err)
	}
	st := SessionStatus{Session: nativeID, Assignment: g.id(p), State: "waiting", Event: reply.Ts}
	write("sessions/"+st.Assignment+".json", st)
	if !ticket.due(st, *g, "") {
		t.Fatal("delayed reply lost")
	}
	c.dir = dir
	follow := e.Mentions[reply.Ts]
	follow.Owner = "review-42"
	var notice sessionTicket
	if err := e.alert(t.Context(), svc, follow.Owner, st, &notice); err != nil || notice.Thread != root.Ts || !notice.due(st, *g, "") {
		t.Fatal(err, notice)
	}
	st.Alert = notice.Alert
	if err := e.alert(t.Context(), svc, follow.Owner, st, &sessionTicket{}); err != nil || follow.Phase != "dispatched" || notice.newAlert(st) {
		t.Fatal(err, follow)
	}
	ping.Text += " edited"
	if err = e.dispatchEvents(t.Context(), svc, dir); err != nil || m.Phase != "retired" || e.Mentions[reply.Ts].Phase != "dispatched" {
		t.Fatal(err, m, e.Mentions[reply.Ts])
	}
	c.EventsSince = ""
	c.RecoverEvent = ""
	write("review-sessions.json", c)
	if _, err = eventGrant(dir, p, ticket); err == nil {
		t.Fatal("revoked")
	}
}
func TestNativeMarkers(t *testing.T) {
	for _, test := range []struct {
		line, state string
		pr          int
	}{{"**OLYMPUS WAITING**", "waiting", 0}, {"OLYMPUS WAITING #42", "waiting", 42}, {"OLYMPUS WAITING #0", "", 0}, {"said OLYMPUS COMPLETE", "", 0}, {"__OLYMPUS COMPLETE__", "complete", 0}} {
		st := SessionStatus{Session: nativeID, Updated: time.Now()}
		stream := fmt.Sprintf(`{"type":"item.completed","item":{"type":"agent_message","text":%q}}`, test.line)
		var summary string
		got, err := sessionEvents(strings.NewReader(stream), "codex", &st, func() error { return nil }, &summary)
		if got != test.state || st.PR != test.pr || (err == nil) != (test.state != "") {
			t.Fatal(test, got, err)
		}
	}
}

func TestReviewInAuthorThread(t *testing.T) {
	for _, active := range []bool{false, true} {
		x := newWakeFixture(t, "author")
		if !active {
			x.session = nil
		}
		x.native = &reviewEnrollment{EventsSince: "9.0", Since: "9.0", dir: x.f.dir}
		p := x.Policy
		m := &Mention{Job: Job{Request: "103.1", Thread: "102.1", Phase: "waiting", Execution: key("mention", p.Workspace, p.Channel, p.Bot, "103.1")}, Actor: p.Sender}
		x.Mentions[m.Request] = m
		tr := x.svc.client.Transport
		x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/conversations.replies") {
				return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"102.1","user":"U1","text":%q},{"ts":"103.1","thread_ts":"102.1","user":"U1","text":"<@U2> Please review #89"}]}`, x.text)), nil
			}
			return tr.RoundTrip(req)
		})
		err := x.answer(t.Context(), x.svc, m, "")
		if err != nil || !x.nativePR(89) {
			t.Errorf("existing author grant=%v review routed=%v phase=%s err=%v", active, x.nativePR(89), m.Phase, err)
		}
	}
}

func TestInvalidMarkerRetainsSubscription(t *testing.T) {
	for _, ref := range []string{"issue", "pull"} {
		st := SessionStatus{Session: nativeID}
		if ref == "issue" {
			st.Issue = 42
		} else {
			st.PR = 31
		}
		var summary string
		_, err := sessionEvents(strings.NewReader(`{"type":"item.completed","item":{"type":"agent_message","text":"unexpected ending"}}`), "codex", &st, func() error { return nil }, &summary)
		if err == nil || st.Issue+st.PR == 0 {
			t.Errorf("%s subscription lost after bad marker: %v", ref, err)
		}
	}
}

func TestInterruptedThreadFollowup(t *testing.T) {
	x := newWakeFixture(t, "thread")
	x.native, _ = reviewConfig(x.f.dir, x.Policy)
	st := x.ThreadSessions["102.1"]
	st.State = "interrupted"
	st.PR = 0
	st.Issue = 0
	x.write("sessions/"+st.Assignment+".json", st)
	delete(x.ThreadSessions, "777.1")
	p := x.Policy
	m := &Mention{Job: Job{Request: "103.1", Thread: "102.1", Phase: "event", Execution: key("mention", p.Workspace, p.Channel, p.Bot, "103.1")}, Actor: p.Sender, Anchor: "102.1"}
	x.Mentions[m.Request] = m
	err := x.dispatchEvents(t.Context(), x.svc, x.f.dir)
	if !errors.Is(err, interrupted) || x.launches != 0 || m.Phase != "event" {
		t.Fatal(err, x.launches, m.Phase)
	}
	st.UnparsedExit = true
	x.write("sessions/"+st.Assignment+".json", st)
	x.Mentions[st.Event].Phase = "event"
	m.Digest = key(m.Actor, "<@U2> follow up")
	tr := x.svc.client.Transport
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/conversations.replies") {
			return response(`{"ok":true,"messages":[{"ts":"103.1","thread_ts":"102.1","user":"U1","text":"<@U2> follow up"}]}`), nil
		}
		return tr.RoundTrip(req)
	})
	if err = x.dispatchEvents(t.Context(), x.svc, x.f.dir); err != nil || x.launches != 1 || x.ticket.Event != m.Request || x.Mentions[st.Event].Phase != "dispatched" {
		t.Fatal(err, x.launches, x.ticket)
	}
	g := x.native.eventGrant(p, m.Thread)
	if !x.ticket.due(st, g, "same") {
		t.Fatal("follow-up refused")
	}
	x.ticket.Event = st.Event
	if x.ticket.due(st, g, "same") {
		t.Fatal("replayed unparsed turn")
	}
}

func TestThreadSwitchStartsFreshDiscussion(t *testing.T) {
	x := newWakeFixture(t, "thread")
	x.native, _ = reviewConfig(x.f.dir, x.Policy)
	st := x.ThreadSessions["102.1"]
	st.Issue, st.PR = 42, 0
	d, err := x.svc.issueDiscussion(t.Context(), 42)
	if err != nil {
		t.Fatal(err)
	}
	st.Discussion = d.Digest
	st.Feedback = 76
	st.subscribe(0, 42)
	if st.Discussion != d.Digest || st.Feedback != 76 {
		t.Fatal("same target lost baseline")
	}
	st.Started = time.Now()
	var summary string
	st.State, err = sessionEvents(strings.NewReader(`{"type":"item.completed","item":{"type":"agent_message","text":"OLYMPUS WAITING #31"}}`), "codex", &st, func() error { return nil }, &summary)
	if err != nil {
		t.Fatal(err)
	}
	if st.Feedback != 0 || st.Discussion != "" {
		t.Fatal("retained issue baseline")
	}
	x.ThreadSessions[st.Event] = st
	delete(x.ThreadSessions, "777.1")
	x.write("sessions/"+st.Assignment+".json", st)
	tr := x.svc.client.Transport
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/reviews") {
			return response("[]"), nil
		}
		return tr.RoundTrip(req)
	})
	err = x.dispatchEvents(t.Context(), x.svc, x.f.dir)
	if err != nil || x.launches != 0 {
		t.Errorf("empty new PR launched %d turns, err=%v", x.launches, err)
	}
}

func TestUnparsedSubscriptionSkipsAutomaticRecovery(t *testing.T) {
	x := newWakeFixture(t, "thread")
	x.native, _ = reviewConfig(x.f.dir, x.Policy)
	st := x.ThreadSessions["102.1"]
	st.State, st.UnparsedExit, st.Boot = "interrupted", true, "previous"
	x.write("sessions/"+st.Assignment+".json", st)
	delete(x.ThreadSessions, "777.1")
	for range 2 {
		if err := x.dispatchEvents(t.Context(), x.svc, x.f.dir); err != nil || x.launches != 0 || x.calls != 0 {
			t.Fatal(err, x.launches, x.calls)
		}
	}
}

func TestThreadHonorsBothRolePauses(t *testing.T) {
	for _, role := range []string{"author", "reviewer"} {
		x := newWakeFixture(t, "thread")
		x.native, _ = reviewConfig(x.f.dir, x.Policy)
		g := x.native.eventGrant(x.Policy, "102.1")
		if g.paused(x.f.dir) {
			t.Fatal(role)
		}
		x.write("pause-"+role, true)
		if !g.paused(x.f.dir) {
			t.Fatal("runner ignored", role)
		}
		if err := x.dispatchEvents(t.Context(), x.svc, x.f.dir); err != nil || x.launches != 0 {
			t.Fatal(role, err, x.launches)
		}
	}
}

func TestUnfinishedAlertRestoredBeforeAcknowledgment(t *testing.T) {
	x := newWakeFixture(t, "review")
	x.native, _ = reviewConfig(x.f.dir, x.Policy)
	m := x.Mentions["102.1"]
	m.Phase, m.Owner = "event", reviewOwner(31)
	for _, state := range []string{"running", "interrupted", "waiting"} {
		st := SessionStatus{Session: nativeID, State: state, Boot: "old", Alert: m.Request}
		ticket := sessionTicket{Thread: "101.1", Event: head}
		if err := x.alert(t.Context(), x.svc, m.Owner, st, &ticket); err != nil {
			t.Fatal(err)
		}
		if state == "waiting" {
			if m.Phase != "dispatched" || ticket.newAlert(st) {
				t.Fatal(m, ticket)
			}
		} else if ticket.Thread != m.Thread || !ticket.newAlert(st) || m.Phase != "event" || !ticket.due(st, SessionGrant{Role: "reviewer", Scope: "team"}, "new") {
			t.Fatal(state, m, ticket)
		}
	}
}

func TestAuthorAlertLeavesOriginalReplyPending(t *testing.T) {
	x := newWakeFixture(t, "author")
	x.native = &reviewEnrollment{EventsSince: "9.0", Since: "9.0", dir: x.f.dir}
	id := x.grant.id(x.Policy)
	st := SessionStatus{Assignment: id, Session: nativeID, State: "waiting", Event: key("102.1"), Started: time.Unix(1, 0)}
	path := "sessions/" + id + ".json"
	x.write(path, st)
	text := "<@U2> follow up on #42"
	a := &Mention{Job: Job{Request: "104.1", Thread: "104.1", Phase: "event"}, Owner: id, Actor: x.Policy.Sender, Digest: key(x.Policy.Sender, text)}
	x.Mentions[a.Request] = a
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/api/conversations.replies" {
			if req.URL.Query().Get("ts") == a.Thread {
				return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"104.1","user":"U1","text":%q}]}`, text)), nil
			}
			return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"102.1","user":"U1","text":%q},{"ts":"103.1","thread_ts":"102.1","user":"U1","text":"<@U2> check the tests"}]}`, x.text)), nil
		}
		return x.request(req)
	})
	for i, thread := range []string{"104.1", "102.1"} {
		if err := x.dispatchSession(t.Context(), x.svc, x.f.dir); err != nil {
			t.Fatal(err)
		}
		if x.launches != i+1 || x.ticket.Thread != thread || x.ticket.Event != key([]string{"102.1", "103.1"}[i]) {
			t.Fatal(i, x.launches, x.ticket)
		}
		st.Event, st.Alert, st.Feedback, st.Discussion = x.ticket.Event, x.ticket.Alert, x.ticket.Feedback, x.ticket.Discussion
		x.write(path, st)
	}
}
