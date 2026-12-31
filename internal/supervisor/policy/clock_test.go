package policy

import (
	"net/http"
	"testing"
	"time"
)

func TestSlackStampPreservesRawAndOrdersNanoseconds(t *testing.T) {
	for _, tt := range []struct {
		stamp string
		sec   int64
		nsec  uint32
	}{
		{"1.1", 1, 100000000},
		{"1.01", 1, 10000000},
		{"1.001", 1, 1000000},
		{"1.0001", 1, 100000},
		{"1.00001", 1, 10000},
		{"1.000001", 1, 1000},
		{"1.0000001", 1, 100},
		{"1.00000001", 1, 10},
		{"1.000000001", 1, 1},
		{"00012.010", 12, 10000000},
		{"0.1", 0, 100000000},
		{"253402300799.999999999", 253402300799, 999999999},
	} {
		t.Run(tt.stamp, func(t *testing.T) {
			stamp, ok := ParseSlackStamp(tt.stamp)
			if !ok || stamp.Raw() != tt.stamp || stamp.Sec() != tt.sec || stamp.Nsec() != tt.nsec {
				t.Fatalf("got %+v (%t) for %q", stamp, ok, tt.stamp)
			}
		})
	}
	for _, stamp := range []string{"", "0", "0.0", "00.000000000", ".1", "1.", "+1.2", "-1.0", "1.1.1", "1.1 ", "1.1234567890", "9223372036854775808.1", "253402300800.0"} {
		t.Run("invalid_"+stamp, func(t *testing.T) {
			if parsed, ok := ParseSlackStamp(stamp); ok || parsed != (SlackStamp{}) {
				t.Fatalf("parsed %+v (%t) for %q", parsed, ok, stamp)
			}
		})
	}
	for _, tt := range []struct {
		left, right string
		want        int
	}{
		{"001.10", "1.1", 0},
		{"10.000000001", "9.999999999", 1},
		{"16.009", "16.01", -1},
		{"253402300799.999999998", "253402300799.999999999", -1},
	} {
		t.Run(tt.left+"_vs_"+tt.right, func(t *testing.T) {
			a, _ := ParseSlackStamp(tt.left)
			b, _ := ParseSlackStamp(tt.right)
			if got, ok := CompareSlackStamps(a, b); !ok || got != tt.want || a.Raw() == b.Raw() {
				t.Fatalf("compare got %d (%t) for %q vs %q", got, ok, a.Raw(), b.Raw())
			}
		})
	}
	if _, ok := CompareSlackStamps(SlackStamp{}, SlackStamp{}); ok {
		t.Fatal("compared missing stamps")
	}
}

func TestLegacyEnrollmentAndDirectCutoffEdges(t *testing.T) {
	for _, tt := range []struct {
		name, utc, direct, source string
		valid, inclusive, strict  bool
	}{
		{"nanosecond_equal", "1970-01-01T00:00:10.000000001Z", "10.000000001", "10.000000001", true, true, false},
		{"equivalent_raw_spelling", "1970-01-01T00:00:10.12+00:00", "010.12", "10.120", true, true, false},
		{"pre_floor", "1970-01-01T00:00:10.000000002Z", "10.000000002", "10.000000001", true, false, false},
		{"after_floor", "1970-01-01T00:00:10.000000001Z", "10.000000001", "10.000000002", true, true, true},
		{"excess_fraction", "1970-01-01T00:00:10.0000000001Z", "10.0", "10.000000001", false, false, false},
		{"non_utc", "1970-01-01T01:00:10+01:00", "10.0", "10.000000001", false, false, false},
		{"invalid_date", "1970-02-31T00:00:10Z", "10.0", "10.000000001", false, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			legacy, ok := LegacyEnrollmentCutoff(tt.utc)
			if ok != tt.valid {
				t.Fatalf("legacy cutoff parsed = %t", ok)
			}
			if !ok {
				return
			}
			direct, _ := legacyDirectCutoff(tt.direct)
			source, _ := ParseSlackStamp(tt.source)
			if legacy.admits(source) != tt.inclusive || direct.admits(source) != tt.strict {
				t.Fatalf("legacy admitted %t, direct admitted %t", legacy.admits(source), direct.admits(source))
			}
		})
	}
}

func sampleClock(principal SlackPrincipal) (ClockBarrier, ClockProfile, SlackClockSample) {
	barrier := ClockBarrier{"retirement-1", principal}
	profile := ClockProfile{principal.Workspace, "issuer", "comparability-attestation", 250 * time.Millisecond}
	date := time.Unix(11, 0).UTC()
	sample := SlackClockSample{Authenticated: Verified, Principal: principal, Barrier: barrier.ID,
		Reference: "origin-sample", OriginDates: []string{date.Format(http.TimeFormat)}, FreshAfterBarrier: true,
		Elapsed: time.Second, Deadline: 2 * time.Second, PreviousOriginDate: date.Add(-time.Second)}
	return barrier, profile, sample
}

func TestSlackClockRequiresTrustedPostBarrierOriginDate(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*ClockProfile, *SlackClockSample)
		want Decision
	}{
		{"verified_upper", func(*ClockProfile, *SlackClockSample) {}, allowed()},
		{"no_clock_profile", func(p *ClockProfile, s *SlackClockSample) { p.Reference = "" }, pending(ClockUnavailable, RetryClock)},
		{"negative_lead", func(p *ClockProfile, s *SlackClockSample) { p.MaximumLead = -1 }, pending(ClockUnavailable, RetryClock)},
		{"wrong_workspace", func(p *ClockProfile, s *SlackClockSample) { s.Principal.Workspace = "TOTHER" }, pending(ClockUnavailable, RetryClock)},
		{"wrong_bot", func(p *ClockProfile, s *SlackClockSample) { s.Principal.Bot = "UOTHER" }, pending(ClockUnavailable, RetryClock)},
		{"unauthenticated", func(p *ClockProfile, s *SlackClockSample) { s.Authenticated = Unknown }, pending(ClockUnavailable, RetryClock)},
		{"before_barrier", func(p *ClockProfile, s *SlackClockSample) { s.FreshAfterBarrier = false }, pending(ClockUnavailable, RetryClock)},
		{"other_barrier", func(p *ClockProfile, s *SlackClockSample) { s.Barrier = "other" }, pending(ClockUnavailable, RetryClock)},
		{"missing_date", func(p *ClockProfile, s *SlackClockSample) { s.OriginDates = nil }, pending(ClockUnavailable, RetryClock)},
		{"duplicate_date", func(p *ClockProfile, s *SlackClockSample) { s.OriginDates = append(s.OriginDates, s.OriginDates[0]) }, pending(ClockUnavailable, RetryClock)},
		{"malformed_date", func(p *ClockProfile, s *SlackClockSample) { s.OriginDates[0] = "not-a-date" }, pending(ClockUnavailable, RetryClock)},
		{"cached", func(p *ClockProfile, s *SlackClockSample) { s.Cached = true }, pending(ClockUnavailable, RetryClock)},
		{"redirected", func(p *ClockProfile, s *SlackClockSample) { s.Redirected = true }, pending(ClockUnavailable, RetryClock)},
		{"provider_regression", func(p *ClockProfile, s *SlackClockSample) { s.PreviousOriginDate = time.Unix(12, 0) }, pending(ClockUnavailable, RetryClock)},
		{"late_call", func(p *ClockProfile, s *SlackClockSample) { s.Elapsed = s.Deadline + time.Nanosecond }, pending(ClockUnavailable, RetryClock)},
		{"upper_overflow", func(p *ClockProfile, s *SlackClockSample) {
			s.OriginDates[0] = time.Unix(maxSlackSecond, 0).UTC().Format(http.TimeFormat)
		}, pending(ClockUnavailable, RetryClock)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			barrier, profile, sample := sampleClock(SlackPrincipal{"TTEST", "UBOT"})
			tt.edit(&profile, &sample)
			cutoff, decision := VerifySlackClock(barrier, profile, sample)
			if decision != tt.want {
				t.Fatalf("got %+v, want %+v", decision, tt.want)
			}
			lower, upper, verified := cutoff.Bounds()
			id, issuer, proof := cutoff.Provenance()
			if decision.Outcome == Allowed {
				if !verified || !lower.IsZero() || !upper.Equal(time.Unix(12, 250000000)) ||
					id != barrier.ID || issuer != profile.Issuer || proof != sample.Reference {
					t.Fatalf("unexpected verified clock cutoff %+v", cutoff)
				}
			} else if cutoff != (Cutoff{}) {
				t.Fatalf("unexpected unverified clock cutoff %+v", cutoff)
			}
		})
	}
}

func TestRecoveryPinOnlyBypassesItsOwnLegacyEventFloor(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*fixture)
		want Decision
	}{
		{"exact_pin", func(*fixture) {}, allowed()},
		{"equivalent_time_is_not_exact_pin", func(f *fixture) {
			f.request.Source.Key.MessageTS = "12.300"
			f.live.Slack.Source = f.request.Source
		}, denied(RequestTooOld)},
		{"pin_cannot_bypass_mention_cutoff", func(f *fixture) { f.member.MentionSince = "12.3" }, denied(RequestTooOld)},
		{"pin_cannot_bypass_primary_roster", func(f *fixture) { f.member.Peers = nil }, denied(SenderIneligible)},
		{"pin_cannot_bypass_pending_retirement", func(f *fixture) {
			f.request.Retirement = &Retirement{Assignment: f.request.Assignment, Barrier: "retirement-1"}
		}, pending(ClockUnavailable, RetryClock)},
		{"pin_cannot_bypass_verified_retirement", func(f *fixture) {
			barrier, profile, sample := sampleClock(f.member.Pin.Principal)
			profile.MaximumLead = 300 * time.Millisecond
			cutoff, _ := VerifySlackClock(barrier, profile, sample)
			f.request.Retirement = &Retirement{f.request.Assignment, barrier.ID, cutoff}
		}, denied(RequestTooOld)},
		{"pin_with_after_retirement_request", func(f *fixture) {
			barrier, profile, sample := sampleClock(f.member.Pin.Principal)
			cutoff, _ := VerifySlackClock(barrier, profile, sample)
			f.request.Retirement = &Retirement{f.request.Assignment, barrier.ID, cutoff}
		}, allowed()},
		{"pin_cannot_use_legacy_retirement", func(f *fixture) {
			f.request.Retirement = &Retirement{f.request.Assignment, "retirement-1", f.member.Enrollment}
		}, pending(ClockUnavailable, RetryClock)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := handoffFixture(t)
			f.request.Trigger = DirectEvent
			f.member.EventSince, f.member.RecoverEvent = "15.0", f.request.Source
			tt.edit(&f)
			verify(t, f, tt.want)
		})
	}
}

func TestSlackAdministrativeBoundaryBindsOperatorNonceAndRead(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*BoundaryChallenge, *BoundaryRead)
		want Decision
	}{
		{"valid_operator_boundary", func(*BoundaryChallenge, *BoundaryRead) {}, allowed()},
		{"wrong_nonce", func(c *BoundaryChallenge, r *BoundaryRead) { r.Nonce = "other" }, pending(ClockUnavailable, RetryClock)},
		{"wrong_issuer", func(c *BoundaryChallenge, r *BoundaryRead) { r.Actor = "UOTHER" }, pending(ClockUnavailable, RetryClock)},
		{"wrong_channel", func(c *BoundaryChallenge, r *BoundaryRead) { r.Channel = "COTHER" }, pending(ClockUnavailable, RetryClock)},
		{"not_read_back", func(c *BoundaryChallenge, r *BoundaryRead) { r.Verification = Unknown }, pending(ClockUnavailable, RetryClock)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := reviewFixture(t)
			f.member.Operator = f.member.Chief
			m, _ := LoadMemberPolicy(f.member)
			barrier := ClockBarrier{"barrier", f.member.Pin.Principal}
			c := BoundaryChallenge{barrier, "challenge-nonce", f.member.Chief, f.member.Pin.Channel}
			r := BoundaryRead{Verification: Verified, Barrier: barrier.ID, Nonce: c.Nonce,
				Principal: barrier.Principal, Actor: c.Issuer, Channel: c.Channel,
				Timestamp: "11.1", Reference: "exact-read-back", FreshAfterBarrier: true}
			tt.edit(&c, &r)
			cutoff, decision := VerifySlackBoundary(m, c, r)
			if decision != tt.want {
				t.Fatalf("got %+v, want %+v", decision, tt.want)
			}
			lower, upper, verified := cutoff.Bounds()
			if decision.Outcome == Allowed && (!verified || !lower.Equal(upper) || !upper.Equal(time.Unix(11, 100000000))) {
				t.Fatalf("unexpected boundary: %+v", cutoff)
			}
		})
	}
}
