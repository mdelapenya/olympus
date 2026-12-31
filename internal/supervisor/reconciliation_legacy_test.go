package supervisor

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestReconciliationClosureWhileBusy(t *testing.T) {
	x := newWakeFixture(t, "review")
	x.native, _ = reviewConfig(x.f.dir, x.Policy)
	tr := x.svc.client.Transport
	closed := false
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if closed && req.URL.Path == "/repos/sample/service/pulls" {
			return response("[]"), nil
		}
		return tr.RoundTrip(req)
	})
	lock, err := sessionLock(x.f.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = x.cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	lock.Close()
	closed = true
	x.rows[0].State = "closed"
	if err = x.cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	closed = false
	x.rows[0].State = "open"
	if err = x.cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if x.launches != 0 {
		t.Fatal("old request launched after closure", x.ticket.Review.Request)
	}
}
func TestReconciliationRevokedPlaceholder(t *testing.T) {
	x := newWakeFixture(t, "review")
	x.native, _ = reviewConfig(x.f.dir, x.Policy)
	x.now = func() time.Time { return time.Unix(101, 0) }
	receipts := x.Receipts
	x.Receipts = map[string]Receipt{}
	for _, r := range receipts {
		m := x.Mentions["102.1"]
		m.Request = "100.1"
		m.Thread = m.Request
		m.Execution = key("mention", x.Policy.Workspace, x.Policy.Channel, x.Policy.Bot, m.Request)
		x.Mentions[m.Request] = m
		r.ID = x.Policy.Workspace + "/" + x.Policy.Channel + "/" + m.Request
		r.Thread = m.Request
		x.Receipts[r.ID] = r
	}
	p, _ := x.svc.convert(x.rows[0])
	x.Jobs = map[int]*Job{31: {Pull: p, Phase: "waiting", Execution: key("placeholder")}}
	body := x.rows[0].Body
	x.rows[0].Body = "Reviewers: @someone"
	if err := x.cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	x.rows[0].Body = body
	m := *x.Mentions["100.1"]
	m.Request = "102.1"
	m.Thread = m.Request
	m.Execution = key("mention", x.Policy.Workspace, x.Policy.Channel, x.Policy.Bot, m.Request)
	x.Mentions[m.Request] = &m
	for id, r := range receipts {
		x.Receipts[id] = r
	}
	if err := x.cycle(t.Context()); err != nil || x.launches != 1 {
		t.Fatal("fresh ping blocked", err, x.Jobs[31].Phase, x.Jobs[31].Revoked, x.launches)
	}
}
func TestReconciliationLateReceiptFence(t *testing.T) {
	for _, target := range []bool{false, true} {
		x := newWakeFixture(t, "review")
		x.native, _ = reviewConfig(x.f.dir, x.Policy)
		x.now = func() time.Time { return time.Unix(103, 0) }
		x.Receipts = map[string]Receipt{}
		m := x.Mentions["102.1"]
		m.Phase = "waiting"
		m.Verdict = ""
		body := x.rows[0].Body
		x.rows[0].Body = "Reviewers: @someone"
		var err error
		if target {
			_, err = x.targetGithub(t.Context(), x.svc, x.f.dir, x.batch.Items[0])
		} else {
			err = x.cycle(t.Context())
		}
		if err != nil {
			t.Fatal(err)
		}
		x.rows[0].Body = body
		if err = x.answer(t.Context(), x.svc, m, ""); err != nil {
			t.Fatal(err)
		}
		if err = x.cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		if x.launches != 0 {
			t.Errorf("target=%v launched stale ping %d cutoff %v", target, x.launches, x.ReviewSessions[31].RetiredAt)
		}
	}
}
func TestReconciliationMissingDetail(t *testing.T) {
	x := newWakeFixture(t, "review")
	x.native, _ = reviewConfig(x.f.dir, x.Policy)
	for id := range x.Receipts {
		x.ReviewSessions = map[int]ReviewSession{31: {Request: id, Head: head}}
	}
	reads := 0
	terminal := x.rows[0]
	terminal.Number, terminal.State = 32, "closed"
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/sample/service/pulls":
			return response("[]"), nil
		case "/repos/sample/service/pulls/31":
			reads++
			return nil, unavailable
		case "/repos/sample/service/pulls/32":
			payload, err := json.Marshal(terminal)
			return response(string(payload)), err
		}
		return x.request(req)
	})
	h := x.f.github
	h.limits[30] = 0
	if len(h.state.Pending) != 1 {
		t.Fatal("missing initial wake")
	}
	sibling := x.batch.Items[0]
	sibling.Number = 32
	x.batch.Items = append(x.batch.Items, sibling)
	if err := h.accept(x.batch); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	x.write("channel.json", channelState{Version: 1, Started: started, LastScan: started, Pending: map[string]map[string]channelRef{}})
	if err := x.f.deliver(func(string, string, string, string, string) {}); err != nil {
		t.Fatal(err)
	}
	var pass githubPass
	err := x.cycle(context.WithValue(t.Context(), passKey{}, &pass))
	t.Logf("details=%d err=%v lastScan=%v held=%v launches=%d", reads, err, x.LastScan, pass.deferred, x.launches)
	if reads == 0 {
		t.Fatal("did not exercise detail lookup")
	}
	x.f.completeScheduled(started, x.Mentions, pass)
	if len(h.state.Pending) != 1 || h.state.Pending[key(x.Policy.Handle, x.batch.Items[0].Key)].Item.Number != 31 {
		t.Fatal("failed detail completed or positively observed sibling lost progress")
	}
}
func TestReconciliationRetiredSecondary(t *testing.T) {
	x := newWakeFixture(t, "review")
	x.native, _ = reviewConfig(x.f.dir, x.Policy)
	x.Policy.secondary = true
	x.svc.Policy = x.Policy
	x.source = x.svc
	x.ReviewSessions = map[int]ReviewSession{31: {RetiredAt: time.Unix(103, 0)}}
	reads := 0
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/repos/sample/service/pulls/31" {
			reads++
			return nil, unavailable
		}
		return x.request(req)
	})
	for range 2 {
		err := x.cycle(t.Context())
		t.Logf("reads=%d err=%v", reads, err)
	}
	if reads > 0 {
		t.Error("retired subscription still requires provider reads")
	}
}
