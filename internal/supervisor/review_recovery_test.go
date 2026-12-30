package supervisor

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestLinkedReviewContext(t *testing.T) {
	p, _ := sessionFixture()
	url := p.url(31)
	for _, suffix := range []string{". Part of #42.", " at " + base + ". See <https://github.com/" + p.Repo + "/issues/42|#42>", " at " + base + ". See https://github.com/" + p.Repo + "/issues/42"} {
		r, ok := p.request(p.Sender, "102.1", "102.1", "<@U2> Please review <"+url+">"+suffix, time.Now())
		if !ok || r.PR != 31 || (suffix[0] == '.' && r.Head != "") || (suffix[0] != '.' && r.Head != base) {
			t.Fatal(suffix, r)
		}
	}
	for _, suffix := range []string{"Also review PR #32.", "Review #32.", "See https://github.com/other/service/issues/42", "See pull request 32."} {
		if _, ok := p.request(p.Sender, "102.1", "102.1", "<@U2> Please review <"+url+"> at "+base+". "+suffix, time.Now()); ok {
			t.Fatal(suffix)
		}
	}
	for _, text := range []string{"<@U2> Please review <" + url + "> at " + base + ". It is part 1 of the #42 plan you accepted.", "<@U2>, review PR <" + url + "|#31> " + base + ", from issue #42", "<@U2> review " + url + " at " + base + "!"} {
		r, ok := p.request(p.Sender, "102.1", "102.1", text, time.Now())
		if !ok || r.PR != 31 || r.Head != base {
			t.Fatal(text, r)
		}
	}
	for _, text := range []string{"<@U2> please review <" + url + "> at " + base + ". See " + p.url(32), "<@U2> please review <" + url + "> at " + base + ". " + head + ".", "<@U2> review <" + url + "> at " + base[:39] + ".", "<@U2> review <" + url + "> at " + base + ". <@U3>", "<@U2> review <https://github.com/other/service/pull/31|#31> at " + base + "."} {
		if _, ok := p.request(p.Sender, "102.1", "102.1", text, time.Now()); ok {
			t.Fatal(text)
		}
	}
}

func TestAdoptReview(t *testing.T) {
	for _, test := range []string{"resume", "not selected", "wrong review", "still active", "edited", "current head", "no verdict"} {
		t.Run(test, func(t *testing.T) {
			x := newWakeFixture(t, "review")
			m := x.Mentions["102.1"]
			x.text = fmt.Sprintf("<@U2> Please review <%s> at %s. Part 1 of #42.", x.Policy.url(31), base)
			m.Digest = key(m.Actor, x.text)
			m.Phase, m.Verdict, m.Subject, m.Anchor = "dispatched", "", -1, m.Thread
			if test == "edited" {
				x.text += " edited"
			}
			x.Receipts = nil
			c, err := reviewConfig(x.f.dir, x.Policy)
			if err != nil {
				t.Fatal(err)
			}
			x.native = c
			if test != "not selected" {
				c.RecoverReview = m.Request
			}
			g := c.eventGrant(x.Policy, m.Thread)
			st := SessionStatus{Assignment: g.id(x.Policy), Event: m.Request, State: "waiting", Turns: 1, Session: nativeID, Started: time.Unix(103, 0), Updated: time.Unix(110, 0)}
			if test == "still active" {
				st.State = "running"
			}
			x.ThreadSessions = map[string]SessionStatus{m.Thread: st}
			x.write("sessions/"+st.Assignment+".json", st)
			if test == "current head" {
				x.rows[0].Head.SHA = base
			}
			x.Jobs = map[int]*Job{31: {Pull: Pull{Number: 31, Head: head}, Phase: "waiting"}}
			x.svc.client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/repos/sample/service/pulls/31/reviews" {
					login := "reader"
					if test == "wrong review" {
						login = "writer"
					}
					if test == "no verdict" {
						return response("[]"), nil
					}
					return response(fmt.Sprintf(`[{"id":11,"user":{"login":%q},"state":"CHANGES_REQUESTED","commit_id":%q,"submitted_at":"1970-01-01T00:01:45Z"}]`, login, base)), nil
				}
				return x.request(req)
			})}
			x.f.config = mentionConfig{Since: "2.0"}
			err = x.receive(t.Context(), x.svc, x.f.config, inbox{})
			if test != "resume" {
				if len(x.ReviewSessions) != 0 || m.Phase != "dispatched" || len(x.ThreadSessions) != 1 {
					t.Fatal("unverified adoption", err)
				}
				return
			}
			if err != nil || len(x.ThreadSessions) != 0 || !x.nativePR(31) || c.recoverReview(x.Policy, m) {
				t.Fatal(err, m, x.ReviewSessions)
			}
			snap := newSnapshot()
			p, err := x.svc.convert(x.rows[0])
			if err != nil {
				t.Fatal(err)
			}
			snap.Pulls[31] = p
			if err = x.nativeReviews(t.Context(), x.svc, snap); err != nil || x.launches != 1 || x.ticket.Previous != nativeID || x.ticket.Event != head || x.Jobs[31].Phase != "retired" {
				t.Fatal(err, x.launches, x.ticket, x.Jobs[31])
			}
		})
	}
}

func TestLinkedPingRoutedBeforeGenericThread(t *testing.T) {
	x := newWakeFixture(t, "review")
	x.native, _ = reviewConfig(x.f.dir, x.Policy)
	x.Receipts = nil
	m := x.Mentions["102.1"]
	m.Phase, m.Verdict, m.Digest = "waiting", "", ""
	x.text = fmt.Sprintf("<@U2> Please review <%s> at %s. Part 1 of #42.", x.Policy.url(31), head)
	x.f.config = mentionConfig{Since: "2.0"}
	if err := x.receive(t.Context(), x.svc, x.f.config, inbox{}); err != nil || !x.nativePR(31) || len(x.ThreadSessions) != 0 || m.Verdict != "REVIEW" {
		t.Fatal(err, m, x.Receipts)
	}
}

func TestReviewPlaceholderRequiresUnstartedJob(t *testing.T) {
	x := newWakeFixture(t, "review")
	r := Receipt{PR: 31}
	for _, job := range []Job{
		{Phase: "waiting", Attempts: 1}, {Phase: "waiting", Request: "prior"}, {Phase: "waiting", Started: time.Now()}, {Phase: "waiting", Revoked: true}, {Phase: "starting"}, {Phase: "publishing"},
	} {
		job.Number = 31
		if err := x.transferReview(t.Context(), x.Policy, r, &job); err == nil {
			t.Fatal(job)
		}
	}
}

func TestConflictingReviewTargets(t *testing.T) {
	p, _ := sessionFixture()
	for _, bot := range []string{"U2", "U3"} {
		p.Bot = bot
		for _, prefix := range []string{"<@U2> <@U3> ", "<@" + bot + "> "} {
			for _, body := range []string{"Please review #42 using " + p.url(31) + " " + head, "Please review " + p.url(31) + " " + head + " and review #42"} {
				if r, ok := p.request(p.Sender, "102.1", "102.1", prefix+body, time.Now()); ok {
					t.Fatal(bot, body, r)
				}
			}
		}
	}
}
