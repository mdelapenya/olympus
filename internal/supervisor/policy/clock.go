package policy

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxSlackSecond = 253402300799 // 9999-12-31T23:59:59Z

// SlackStamp keeps the exact provider ID alongside its normalized ordering key.
type SlackStamp struct {
	raw  string
	sec  int64
	nsec uint32
}

func (s SlackStamp) Raw() string  { return s.raw }
func (s SlackStamp) Sec() int64   { return s.sec }
func (s SlackStamp) Nsec() uint32 { return s.nsec }

// ParseSlackStamp accepts the historical decimal form, including leading zeros.
func ParseSlackStamp(raw string) (SlackStamp, bool) {
	seconds, fraction, found := strings.Cut(raw, ".")
	if !found || len(fraction) > 9 || !decimal(seconds) || !decimal(fraction) {
		return SlackStamp{}, false
	}
	sec, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil || sec > maxSlackSecond {
		return SlackStamp{}, false
	}
	nsec, err := strconv.ParseUint(fraction+strings.Repeat("0", 9-len(fraction)), 10, 32)
	if err != nil || sec == 0 && nsec == 0 {
		return SlackStamp{}, false
	}
	return SlackStamp{raw, sec, uint32(nsec)}, true
}

func decimal(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// CompareSlackStamps compares normalized time and signals invalid zero values.
func CompareSlackStamps(a, b SlackStamp) (int, bool) {
	if a.raw == "" || b.raw == "" {
		return 0, false
	}
	return a.instant().Compare(b.instant()), true
}

func (s SlackStamp) instant() time.Time {
	return time.Unix(s.sec, int64(s.nsec)).UTC()
}

type cutoffKind uint8

const (
	legacyInclusive cutoffKind = iota + 1
	legacyDirect
	verifiedSlack
)

// Cutoff is an ordering boundary. Its zero value represents a pending barrier.
type Cutoff struct {
	lower, upper time.Time
	kind         cutoffKind
	principal    SlackPrincipal
	barrier      string
	issuer       string
	proof        string
	profile      string
}

// Bounds exposes the recorded time interval. The lower bound can be unknown.
func (c Cutoff) Bounds() (lower, upper time.Time, verified bool) {
	return c.lower, c.upper, c.kind == verifiedSlack
}

// Provenance identifies a verified cutoff's durable barrier, issuer and proof.
func (c Cutoff) Provenance() (barrier, issuer, proof string) {
	return c.barrier, c.issuer, c.proof
}

// LegacyEnrollmentCutoff preserves the inclusive UTC enrollment boundary.
func LegacyEnrollmentCutoff(raw string) (Cutoff, bool) {
	if !utcStamp.MatchString(raw) {
		return Cutoff{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || !clockInstant(at) {
		return Cutoff{}, false
	}
	return Cutoff{upper: at.UTC(), kind: legacyInclusive}, true
}

func clockInstant(at time.Time) bool {
	return !at.IsZero() && at.Unix() >= 0 && at.Unix() <= maxSlackSecond
}

func legacyDirectCutoff(raw string) (Cutoff, bool) {
	at, ok := ParseSlackStamp(raw)
	if !ok {
		return Cutoff{}, false
	}
	return Cutoff{upper: at.instant(), kind: legacyDirect}, true
}

func (c Cutoff) admits(stamp SlackStamp) bool {
	order := stamp.instant().Compare(c.upper)
	return order > 0 || order == 0 && c.kind == legacyInclusive
}

// ClockBarrier identifies a committed enrollment or retirement observation.
type ClockBarrier struct {
	ID        string
	Principal SlackPrincipal
}

// ClockProfile attests comparability between Slack Date and message time.
type ClockProfile struct {
	Workspace, Issuer, Reference string
	MaximumLead                  time.Duration
}

// SlackClockSample describes a fresh authenticated auth.test observation.
// The adapter supplies the origin headers and measures elapsed time monotonically.
type SlackClockSample struct {
	Authenticated      FactState
	Principal          SlackPrincipal
	Barrier, Reference string
	OriginDates        []string
	FreshAfterBarrier  bool
	Cached, Redirected bool
	Elapsed, Deadline  time.Duration
	PreviousOriginDate time.Time
}

// VerifySlackClock derives the strict upper boundary for an authenticated sample.
func VerifySlackClock(barrier ClockBarrier, profile ClockProfile, sample SlackClockSample) (Cutoff, Decision) {
	if barrier.ID == "" || !barrier.Principal.valid() || profile.Workspace != barrier.Principal.Workspace ||
		profile.Issuer == "" || profile.Reference == "" || profile.MaximumLead < 0 ||
		sample.Authenticated != Verified || sample.Principal != barrier.Principal || sample.Barrier != barrier.ID ||
		sample.Reference == "" || !sample.FreshAfterBarrier || sample.Cached || sample.Redirected ||
		sample.Elapsed < 0 || sample.Deadline <= 0 || sample.Elapsed > sample.Deadline || len(sample.OriginDates) != 1 {
		return Cutoff{}, pending(ClockUnavailable, RetryClock)
	}
	date, err := http.ParseTime(sample.OriginDates[0])
	if err != nil || !clockInstant(date) || date.UTC().Format(http.TimeFormat) != sample.OriginDates[0] ||
		!sample.PreviousOriginDate.IsZero() && date.Before(sample.PreviousOriginDate) {
		return Cutoff{}, pending(ClockUnavailable, RetryClock)
	}
	upper := date.Add(time.Second).Add(profile.MaximumLead)
	if !clockInstant(upper) {
		return Cutoff{}, pending(ClockUnavailable, RetryClock)
	}
	return Cutoff{upper: upper, kind: verifiedSlack, principal: barrier.Principal, barrier: barrier.ID,
		issuer: profile.Issuer, proof: sample.Reference, profile: profile.Reference}, allowed()
}

// BoundaryChallenge is a private, post-barrier administrative authorization.
type BoundaryChallenge struct {
	Barrier ClockBarrier
	Nonce   string
	Issuer  string
	Channel string
}

// BoundaryRead is a fresh read of the operator's exact Slack boundary message.
type BoundaryRead struct {
	Verification      FactState
	Barrier, Nonce    string
	Principal         SlackPrincipal
	Actor, Channel    string
	Timestamp         string
	Reference         string
	FreshAfterBarrier bool
}

// VerifySlackBoundary derives a strict boundary from an authorized operator read-back.
func VerifySlackBoundary(member MemberPolicy, challenge BoundaryChallenge, observed BoundaryRead) (Cutoff, Decision) {
	if member.decision.Outcome != Allowed {
		return Cutoff{}, member.currentDecision()
	}
	pin := member.input.Pin
	barrier := challenge.Barrier
	stamp, ok := ParseSlackStamp(observed.Timestamp)
	if barrier.ID == "" || barrier.Principal != pin.Principal || challenge.Nonce == "" ||
		challenge.Issuer == "" || challenge.Issuer != member.input.Operator || challenge.Channel != pin.Channel ||
		observed.Verification != Verified || observed.Principal != barrier.Principal ||
		!observed.FreshAfterBarrier || observed.Barrier != barrier.ID || observed.Nonce != challenge.Nonce ||
		observed.Actor != challenge.Issuer || observed.Channel != challenge.Channel || observed.Reference == "" || !ok {
		return Cutoff{}, pending(ClockUnavailable, RetryClock)
	}
	at := stamp.instant()
	return Cutoff{lower: at, upper: at, kind: verifiedSlack, principal: barrier.Principal, barrier: barrier.ID,
		issuer: challenge.Issuer, proof: observed.Reference}, allowed()
}
