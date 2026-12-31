package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"golang.org/x/sys/unix"
)

const launchWindow = 5 * time.Second

// The lifetime lock can precede this gate. A revoker takes only the gate.
// A local process must never inherit the gate descriptor.
func authorizationGate(ctx context.Context, dir string) (*os.File, error) {
	ctx, cancel := context.WithTimeout(ctx, launchWindow)
	defer cancel()
	f, err := os.OpenFile(filepath.Join(dir, "session-authorization.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
		}
	}()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		err = invalid
		return nil, err
	}
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			err = ctx.Err()
			return nil, err
		case <-poll.C:
		}
	}
}

const (
	localReserved = "reserved"
	localStarting = "starting"
	localStarted  = "local-started"
	localRunning  = "running"
	localRejected = "rejected-before-start"
	localFinished = "finished"
)

// The attempt path is based on the exact delivery, never the latest status of
// its session. A surviving starting or started record cannot prove nonexecution.
type localAttempt struct {
	Delivery, Envelope, State string
	Boot, Native              string
	PID                       int
}

func (t sessionTicket) attemptPath(dir string) string {
	return filepath.Join(dir, "sessions", "attempt-"+t.Delivery+".json")
}

func (t sessionTicket) localAttempt(dir string) (localAttempt, error) {
	var a localAttempt
	if !ticketID.MatchString(t.Delivery) {
		return a, invalid
	}
	err := readPrivate(t.attemptPath(dir), &a)
	if err == nil {
		if a.Delivery != t.Delivery || a.Envelope != key("native-attempt", t) {
			return a, invalid
		}
		switch a.State {
		case localReserved, localStarting, localStarted, localRunning, localRejected, localFinished:
		default:
			return a, invalid
		}
	}
	return a, err
}

func (t sessionTicket) writeAttempt(dir string, a localAttempt) error {
	if !ticketID.MatchString(t.Delivery) {
		return invalid
	}
	a.Delivery, a.Envelope = t.Delivery, key("native-attempt", t)
	return privatejson.WriteDurable(t.attemptPath(dir), a, 0600)
}

func (t sessionTicket) rejectLocal(dir, path string, a localAttempt) error {
	a.State = localRejected
	if err := t.writeAttempt(dir, a); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
