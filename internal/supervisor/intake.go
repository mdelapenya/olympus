package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Only the pipe reader runs concurrently. The member loop remains the sole
// journal writer, including when a second repository owns the active worker.
type intakeKey struct{}
type routingOnly struct{}
type workerIntake struct {
	incoming <-chan struct{}
	wake     func(context.Context) <-chan struct{}
	route    func(context.Context) error
}

func readWorkerResult(ctx context.Context, dec *json.Decoder, r *result) error {
	intake, ok := ctx.Value(intakeKey{}).(workerIntake)
	if !ok {
		return dec.Decode(r)
	}
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- dec.Decode(r); cancel() }()
	socket := intake.wake(wait)
	for {
		select {
		case err := <-done:
			return err
		case <-intake.incoming:
		case <-socket:
			socket = nil
		}
		if wait.Err() != nil {
			return <-done
		}
		// A failed read leaves durable references for the normal reconciliation
		// pass. An invalid journal must prevent publication of this worker result.
		pass, stop := context.WithTimeout(context.WithValue(wait, routingOnly{}, true), 10*time.Second)
		err := intake.route(pass)
		stop()
		if errors.Is(err, invalid) {
			<-done
			return invalid
		}
		if socket == nil && err == nil && wait.Err() == nil {
			socket = intake.wake(wait)
		}
	}
}
