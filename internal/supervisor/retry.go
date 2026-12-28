package supervisor

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Each reviewer owns this state on its serial event loop. Never retain
// response bodies, URLs, credentials or provider-supplied error strings.
type ProviderHealth struct {
	Reason    string
	Identity  bool
	Operation string
	Failures  int
	RetryAt   time.Time
}
type retryBook map[string]ProviderHealth
type retryKey struct{}

func withRetries(ctx context.Context, b retryBook) context.Context {
	return context.WithValue(ctx, retryKey{}, b)
}
func retries(ctx context.Context) retryBook { b, _ := ctx.Value(retryKey{}).(retryBook); return b }
func (b retryBook) gate(provider string) error {
	h := b[provider]
	if time.Now().Before(h.RetryAt) {
		return fmt.Errorf("%s %s, retry after %s: %w", provider, h.Reason, h.RetryAt.Format(time.RFC3339), unavailable)
	}
	return nil
}
func retryAfter(raw string, now time.Time) time.Time {
	if seconds, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 31); err == nil {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	at, _ := http.ParseTime(raw)
	return at
}
func (b retryBook) fail(provider, reason, header string, identity bool, operation string) error {
	if b == nil {
		return fmt.Errorf("%s %s: %w", provider, reason, unavailable)
	}
	now := time.Now().UTC()
	h := b[provider]
	h.Operation = operation
	h.Reason = reason
	h.Identity = identity
	h.Failures = min(8, h.Failures+1)
	delay := min(15*time.Minute, time.Minute<<(h.Failures-1))
	h.RetryAt = now.Add(delay + time.Duration(rand.Int64N(int64(delay/4))))
	if at := retryAfter(header, now); at.After(h.RetryAt) {
		h.RetryAt = at.UTC()
	}
	b[provider] = h
	return b.gate(provider)
}
func (b retryBook) verified(provider string) {
	if b[provider].Identity {
		delete(b, provider)
	}
}
