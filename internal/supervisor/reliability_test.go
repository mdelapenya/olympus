package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUnmatchedReceiptSurvivesRestart(t *testing.T) {
	f := setup()
	e := f.restart()
	e.Receipts["ping"] = Receipt{ID: "ping", PR: 1, Seen: f.now, Actor: "U1"}
	s := newSnapshot()
	s.excluded[1] = "policy-excluded"
	e.classify(s)
	raw, _ := json.Marshal(e.Journal)
	var j Journal
	if json.Unmarshal(raw, &j) != nil {
		t.Fatal("restart")
	}
	check := func(state string) {
		q := j.requests(f.now.Add(time.Minute))
		if len(q) != 1 || q[0].State != state || q[0].AgeSeconds != 60 {
			t.Fatal(q)
		}
	}
	check("policy-excluded")
	s.excluded[1] = "reassigned"
	j.classify(s)
	check("reassigned")
	j.Jobs[1] = &Job{Phase: "running", Request: "ping", Execution: "run"}
	check("accepted")
	j.Jobs[1].Phase = "complete"
	check("confirmed")
}

type failedPrep struct{}

func (failedPrep) run(context.Context, Policy, Job, func() error) (result, error) {
	return result{}, preparationError("fetch")
}
func TestPreparationBudget(t *testing.T) {
	f := setup()
	for i := 1; i <= 4; i++ {
		e := f.restart()
		e.worker = failedPrep{}
		if err := e.cycle(t.Context()); err == nil {
			t.Fatal("expected failure")
		}
		j := f.restart().Jobs[1]
		if e.Runs != 0 || j.Attempts != 0 || j.Preparations != min(i, 3) || j.PreparationFailure != "fetch" {
			t.Fatal(e.Runs, j)
		}
	}
	f = setup()
	f.failure = "worker"
	e := f.restart()
	if e.cycle(t.Context()) == nil || f.restart().Runs != 1 || f.restart().Jobs[1].Phase != "running" {
		t.Fatal("missing durable release")
	}
}

func TestProviderCooldownAndIndependentIntake(t *testing.T) {
	for _, status := range []int{401, 429, 503} {
		calls := 0
		svc := service{policy(), "gh", "bot", "bot", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "slack.com" {
				return response(`{"ok":true,"team_id":"T1","user_id":"U2"}`), nil
			}
			calls++
			if calls <= 2 {
				r := response("private diagnostic")
				r.StatusCode = status
				r.Header = http.Header{"Retry-After": {"600"}}
				return r, nil
			}
			return response(`{"data":{"viewer":{"login":"reader"}}}`), nil
		})}}
		b := retryBook{}
		now := time.Now()
		for i := 1; i <= 2; i++ {
			ctx := withRetries(t.Context(), b)
			if svc.identity(ctx) == nil || b["github"].Failures != i {
				t.Fatal(status, b)
			}
			if status != 401 && b["github"].RetryAt.Before(now.Add(600*time.Second)) {
				t.Fatal(b)
			}
			data, _ := json.Marshal(b)
			b = retryBook{}
			if json.Unmarshal(data, &b) != nil {
				t.Fatal("restore")
			}
			ctx = withRetries(t.Context(), b)
			for range 20 {
				if svc.identity(ctx) == nil || svc.slackIdentity(ctx) != nil {
					t.Fatal("isolation")
				}
			}
			if calls != i {
				t.Fatal("ignored cooldown", calls)
			}
			h := b["github"]
			h.RetryAt = time.Time{}
			b["github"] = h
		}
		if err := svc.identity(withRetries(t.Context(), b)); err != nil || calls != 3 || len(b) != 0 {
			t.Fatal(err, calls)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	if !retryAfter(now.Format(http.TimeFormat), now).Equal(now) {
		t.Fatal("HTTP date")
	}
}

func TestReplaceWithdrawnRequest(t *testing.T) {
	for _, edit := range []bool{false, true} {
		testReplaceWithdrawn(t, edit)
	}
}
func testReplaceWithdrawn(t *testing.T, edit bool) {
	f := setup()
	e := f.restart()
	e.worker = failedPrep{}
	if e.cycle(t.Context()) == nil {
		t.Fatal("expected prep failure")
	}
	if edit {
		for id, r := range f.Requests {
			r.PR = 2
			f.Requests[id] = r
		}
	} else {
		f.Requests = map[string]Receipt{}
	}
	f.now = f.now.Add(time.Second)
	r, ok := policy().request("U1", fmt.Sprintf("%d.100000", f.now.Unix()), "20.1", "<@U2> Please review #1", f.now)
	if !ok {
		t.Fatal("ping")
	}
	r.Head = head
	f.Requests[r.ID] = r
	if f.tick(t).Jobs[1].Phase != "retired" {
		t.Fatal("old request retained")
	}
	f.tick(t)
	e = f.tick(t)
	if e.Runs != 1 || e.Jobs[1].Thread != "20.1" || e.Jobs[1].Phase != "complete" {
		t.Fatal(e.Jobs[1])
	}
}

func TestInventoryDoesNotResetDetailBackoff(t *testing.T) {
	b := retryBook{}
	svc := service{policy(), "gh", "bot", "bot", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		r := response("{}")
		if req.URL.Path == "/detail" {
			r.StatusCode = 429
		}
		return r, nil
	})}}
	for i := 1; i <= 3; i++ {
		ctx := withRetries(t.Context(), b)
		if svc.api(ctx, "gh", github+"/inventory", nil, &struct{}{}) != nil || svc.api(ctx, "gh", github+"/detail", nil, &struct{}{}) == nil || b["github"].Failures != i {
			t.Fatal(b)
		}
		h := b["github"]
		h.RetryAt = time.Time{}
		b["github"] = h
		data, _ := json.Marshal(b)
		b = retryBook{}
		if json.Unmarshal(data, &b) != nil {
			t.Fatal("restore")
		}
	}
}

func TestCoalescedReceiptsAfterRestart(t *testing.T) {
	f := setup()
	r, ok := policy().request("U1", "11.1", "11.1", "<@U2> Please review #1", f.now)
	if !ok {
		t.Fatal("request")
	}
	r.Head = head
	f.Requests[r.ID] = r
	f.tick(t)
	f.tick(t)
	f.Requests = nil
	f.tick(t)
	e := f.restart()
	qs := e.requests(f.now)
	if len(qs) != 2 || e.Runs != 1 || qs[0].State != "confirmed" || qs[1].State != "confirmed" || qs[0].Execution != qs[1].Execution {
		t.Fatal(qs)
	}
}

func TestContextChurnDoesNotSpendPreparations(t *testing.T) {
	f := setup()
	e := f.restart()
	p := f.Pulls[1]
	p.ReplyID = 5
	p.ReplyKey = "old"
	e.Receipts = f.Requests
	e.source = service{policy(), "gh", "bot", "bot", &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return response("[]"), nil })}}
	for range 3 {
		if err := e.step(t.Context(), f.Snapshot, p, f.now); err != changed || e.Jobs[1].Preparations != 0 {
			t.Fatal(err, e.Jobs[1])
		}
	}
	e.source = f
	if err := e.cycle(t.Context()); err != nil || e.Runs != 1 || e.Jobs[1].Preparations != 1 {
		t.Fatal(err, e.Jobs[1])
	}
}

type crashClaim struct{ *fixture }

func (c crashClaim) claim(ctx context.Context, j Job) error {
	if err := c.fixture.claim(ctx, j); err != nil {
		return err
	}
	return interrupted
}
func TestClaimIntentSurvivesCrash(t *testing.T) {
	for _, remove := range []bool{false, true} {
		f := setup()
		e := f.restart()
		e.store = crashClaim{f}
		if e.cycle(t.Context()) == nil || f.restart().Jobs[1].Phase != "starting" {
			t.Fatal("missing intent")
		}
		p := f.Pulls[1]
		if remove {
			p.Assigned = false
		} else {
			p.Head = base
		}
		f.Pulls[1] = p
		f.Requests = nil
		f.tick(t)
		if len(f.events) < 2 || f.events[1] != "close" {
			t.Fatal(f.events)
		}
	}
}

func TestScannerSharesSlackDeadlineAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	f := &subscription{dir: dir}
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 2)
	ctx := withRetries(t.Context(), retryBook{})
	go func() {
		done <- f.slackCall(ctx, func() error {
			close(started)
			<-release
			return retries(ctx).fail("slack", "rate-limited", "600", false, "history")
		})
	}()
	<-started
	probe := func(s *subscription) error {
		return s.slackCall(withRetries(t.Context(), retryBook{}), func() error { t.Error("early call"); return nil })
	}
	go func() { done <- probe(f) }()
	close(release)
	if <-done == nil || <-done == nil || probe(&subscription{dir: dir}) == nil {
		t.Fatal("cooldown lost")
	}
}

func TestFractionalSlackEnrollment(t *testing.T) {
	since := time.Unix(100, 750000000)
	for ts, want := range map[string]bool{"100.250000": false, "100.750000": true, "100.9": true, "99.9": false, "100.750000001": true, "100.7500000001": false} {
		if enrolled(ts, since) != want {
			t.Fatal(ts)
		}
	}
	if laterStamp("99.9", "100.1") != "100.1" || slackTime("100.750").After(since) {
		t.Fatal("incorrect boundary")
	}
}

func TestRemovalWithUnavailableSlack(t *testing.T) {
	for _, fail := range []string{"blocked-detail", "uncertain-post", "inventory", "partial-inventory"} {
		t.Run(fail, func(t *testing.T) {
			f := setup()
			f.tick(t)
			original := *f.tick(t).Jobs[1]
			post := key(original.Execution, "retired")
			p := original.Pull
			p.Assigned = false
			f.Pulls[1] = p
			switch fail {
			case "blocked-detail":
				f.details[1] = true
				f.blocked[1] = unavailable
			case "uncertain-post":
				f.failure = "post"
			case "inventory":
				f.Pulls[1] = original.Pull
				f.excluded[1] = "reassigned"
				f.blocked[1] = unavailable
			case "partial-inventory":
				delete(f.Pulls, 1)
				f.excluded[1] = "reassigned"
				f.failure = "partial"
			}
			if f.restart().cycle(t.Context()) == nil {
				t.Fatal("expected incomplete scan or notice")
			}
			persisted := f.restart()
			if j := persisted.Jobs[1]; !j.Revoked || j.Execution != original.Execution || !j.RetiredAt.Equal(f.now) || persisted.Runs != 1 {
				t.Fatalf("missing durable retirement: %+v", j)
			}
			if fail == "uncertain-post" && (persisted.Writes[post] != "posting" || !f.Posts[post]) {
				t.Fatal("failed response lost the notice intent or delivery")
			}
			delete(f.blocked, 1)
			delete(f.excluded, 1)
			f.failure = ""
			p = original.Pull
			for _, revision := range []string{head, base} {
				p.Head = revision
				f.Pulls[1] = p
				e := f.tick(t)
				if j := e.Jobs[1]; e.Runs != 1 || j.Phase != "retired" || j.Execution != original.Execution {
					t.Fatalf("old request restarted on %s: %+v", revision, j)
				}
			}
			if len(f.Posts) != 3 || !f.Posts[post] {
				t.Fatal("unexpected retirement notices", f.Posts)
			}
			f.now = f.now.Add(time.Second)
			stamp := fmt.Sprintf("%d.1", f.now.Unix())
			fresh, ok := policy().request("U1", stamp, stamp, "<@U2> Please review #1", f.now)
			if !ok {
				t.Fatal("fresh request fixture")
			}
			fresh.Head = base
			f.Requests[fresh.ID] = fresh
			f.tick(t)
			e := f.tick(t)
			if j := e.Jobs[1]; e.Runs != 2 || j.Generation != original.Generation+1 || j.Request != fresh.ID || j.Inherited || j.Execution == original.Execution {
				t.Fatalf("fresh request did not start an independent generation: %+v", j)
			}
		})
	}
}

func TestCooldownPrecedesPostIntent(t *testing.T) {
	f := setup()
	e := f.restart()
	sub := &subscription{dir: t.TempDir()}
	ctx := withRetries(t.Context(), retryBook{})
	if sub.slackCall(ctx, func() error { return retries(ctx).fail("slack", "rate-limited", "600", false, "history") }) == nil {
		t.Fatal("missing deadline")
	}
	j := &Job{Execution: "x"}
	work := withSlackGate(withRetries(t.Context(), retryBook{}), sub)
	if e.notify(work, f.Snapshot, j, "accept", "test") == nil || len(e.Writes) != 0 || len(f.Posts) != 0 {
		t.Fatal(e.Writes)
	}
	retries(ctx)["slack"] = ProviderHealth{}
	if err := os.Remove(filepath.Join(sub.dir, "slack-retry.json")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := e.notify(withSlackGate(ctx, sub), f.Snapshot, j, "accept", "test"); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.Posts) != 1 {
		t.Fatal(f.Posts)
	}
}

func TestNoReminderBeforeRetry(t *testing.T) {
	f := setup()
	f.Requests = nil
	e := f.tick(t)
	f.now = f.now.Add(48 * time.Hour)
	e.Backlog.Retry = []string{"11.1"}
	if err := e.cycle(t.Context()); err != nil || len(f.Posts) > 0 {
		t.Fatal(err, f.Posts)
	}
	e.Backlog.Retry = nil
	if err := e.cycle(t.Context()); err != nil || len(f.Posts) != 1 {
		t.Fatal(err, f.Posts)
	}
}

func TestSharedIdentityMismatch(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	svc := service{policy(), "gh", "bot", "bot", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		return response(`{"ok":true,"team_id":"T1","user_id":"wrong"}`), nil
	})}}
	for range 2 {
		ctx := withSlackGate(withRetries(t.Context(), retryBook{}), &subscription{dir: dir})
		if svc.slackIdentity(ctx) == nil || retries(ctx)["slack"].Reason != "identity-mismatch" || calls != 1 {
			t.Fatal(calls, retries(ctx))
		}
	}
}

type removedConfirm struct {
	*fixture
	after int
}

func (r *removedConfirm) confirm(ctx context.Context, j *Job) (Snapshot, error) {
	r.after--
	if r.after > 0 {
		return r.Snapshot, nil
	}
	s := newSnapshot()
	p := r.Pulls[1]
	p.Assigned = false
	s.Pulls[1] = p
	return s, unavailable
}
func TestRemovedDuringConfirm(t *testing.T) {
	for _, n := range []int{1, 2} {
		f := setup()
		e := f.restart()
		e.source = &removedConfirm{f, n}
		if e.cycle(t.Context()) == nil || !f.restart().Jobs[1].Revoked {
			t.Fatal("missing removal")
		}
		f.Requests = nil
		f.tick(t)
		e = f.tick(t)
		if e.Jobs[1].Phase != "retired" || len(f.Reviews) != 0 {
			t.Fatal(e.Jobs[1])
		}
	}
}

func TestRetryScheduleBoundsAndReset(t *testing.T) {
	var s retrySchedule
	for i := range 20 {
		d := s.next(time.Minute, unavailable)
		want := min(15*time.Minute, time.Minute<<i)
		if d < want || d >= want+want/4 {
			t.Fatal(i, d)
		}
	}
	if s.next(time.Minute, nil) != time.Minute || s.next(time.Minute, unavailable) >= 2*time.Minute {
		t.Fatal("failed to reset")
	}
}
