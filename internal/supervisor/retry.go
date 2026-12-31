package supervisor

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"golang.org/x/sys/unix"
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
	h.RetryAt = now.Add(retryDelay(time.Minute, h.Failures))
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

type slackGateKey struct{}

func withSlackGate(ctx context.Context, f *subscription) context.Context {
	return context.WithValue(ctx, slackGateKey{}, f)
}

// Run an entire logical operation under one gate, including validation.
// Nested API calls use the same retry book without reentering the mutex.
func gatedSlack(ctx context.Context, call func(context.Context) error) error {
	if f, ok := ctx.Value(slackGateKey{}).(*subscription); ok {
		return f.slackCall(ctx, func() error { return call(context.WithValue(ctx, slackGateKey{}, struct{}{})) })
	}
	return call(ctx)
}

// Serialize only this identity's Slack calls, including the response that
// sets Retry-After. The scanner never reads or mutates the member journal.
func (f *subscription) slackCall(ctx context.Context, call func() error) error {
	f.slackMu.Lock()
	defer f.slackMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// The detached reviewer has its own process and mutex. Keep the
	// provider call and its durable cooldown atomic across both processes.
	lock, err := os.OpenFile(filepath.Join(f.dir, "slack-retry.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return invalid
	}
	defer lock.Close()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return unavailable
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	path := filepath.Join(f.dir, "slack-retry.json")
	b := retries(ctx)
	var saved ProviderHealth
	if err := readPrivate(path, &saved); err != nil {
		if !os.IsNotExist(err) {
			return invalid
		}
		saved = b["slack"]
	}
	if saved.Reason != "" {
		b["slack"] = saved
	} else {
		delete(b, "slack")
	}
	if err := b.gate("slack"); err != nil {
		return err
	}
	err = call()

	if h := b["slack"]; h != saved {
		if privatejson.WriteDurable(path, h, 0600) != nil {
			return invalid
		}
	}
	return err
}

// Healthy reconciliation keeps a fixed cadence. Failed operations spread
// probes across the interval, without shortening an external Retry-After.
func retryDelay(base time.Duration, failures int) time.Duration {
	if failures <= 0 {
		return base
	}
	delay := min(15*time.Minute, base<<min(8, failures-1))
	return delay + time.Duration(rand.Int64N(max(1, int64(delay/4))))
}

type retrySchedule struct{ failures int }

func (s *retrySchedule) next(base time.Duration, err error) time.Duration {
	if err == nil {
		s.failures = 0
	} else {
		s.failures = min(9, s.failures+1)
	}
	return retryDelay(base, s.failures)
}

// A failed scope keeps its own backoff. A coalesced wake interrupts the idle
// interval after successful work but cannot bypass a failure cooldown.
func runScopedRetry(ctx context.Context, every time.Duration, wake <-chan struct{}, pass func() error) {
	var schedule retrySchedule
	for ctx.Err() == nil {
		err := pass()
		activeWake := wake
		if err != nil {
			activeWake = nil
		}
		timer := time.NewTimer(min(75*time.Second, schedule.next(every, err)))
		select {
		case <-ctx.Done():
		case <-activeWake:
		case <-timer.C:
		}
		timer.Stop()
	}
}
