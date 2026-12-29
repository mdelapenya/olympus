package supervisor

import (
	"context"
	"net/http"
	"strconv"
	"time"
)

// The observer App has no bearing on the identity paying for reads.
type githubUsage struct {
	Requests []time.Time
	RetryAt  time.Time
}
type githubMeter struct {
	inbox        *githubInbox
	installation int64
}
type meterKey struct{}

func (m githubMeter) reserve() error {
	h := m.inbox
	h.mu.Lock()
	defer h.mu.Unlock()
	id := m.installation
	u := h.state.Usage[id]
	now := time.Now().UTC()
	for len(u.Requests) > 0 && !u.Requests[0].After(now.Add(-time.Hour)) {
		u.Requests = u.Requests[1:]
	}
	if h.stopped || id <= 0 || len(u.Requests) >= h.limits[id] || now.Before(u.RetryAt) {
		return inboxUnavailable
	}
	u.Requests = append(u.Requests, now)
	h.state.Usage[id] = u
	return h.save()
}
func (m githubMeter) observe(resp *http.Response) error {
	now := time.Now().UTC()
	until := retryAfter(resp.Header.Get("Retry-After"), now)
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		reset, _ := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64)
		if at := time.Unix(reset, 0); at.After(until) {
			until = at
		}
	} else if resp.StatusCode != 429 && resp.StatusCode != 403 && until.IsZero() {
		return nil
	}
	if !until.After(now) {
		until = now
	}
	until = until.Add(retryDelay(time.Minute, 1))
	h := m.inbox
	h.mu.Lock()
	defer h.mu.Unlock()
	u := h.state.Usage[m.installation]
	if until.After(u.RetryAt) {
		u.RetryAt = until
		h.state.Usage[m.installation] = u
		return h.save()
	}
	return nil
}
func targeted(ctx context.Context) bool {
	_, ok := ctx.Value(meterKey{}).(githubMeter)
	return ok
}
