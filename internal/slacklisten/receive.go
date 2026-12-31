package slacklisten

import (
	"context"
	"encoding/json"
	"maps"
	"time"
)

type result struct {
	event   event
	failure *failure
}

type envelope struct {
	ID      json.RawMessage `json:"envelope_id"`
	Type    string
	Reason  string
	Payload struct{ Event event }
}

func (l *listener) readSocket(ctx context.Context, conn socket, packets chan<- result) {
	send := func(p result) {
		select {
		case packets <- p:
		case <-ctx.Done():
		}
	}
	for ctx.Err() == nil {
		data, err := conn.Read(ctx)
		if err != nil {
			send(result{failure: &failure{message: "websocket disconnected"}})
			return
		}
		var packet envelope
		if json.Unmarshal(data, &packet) != nil {
			continue
		}
		if packet.Type == "events_api" && packet.Payload.Event.Type == "app_mention" && l.persist(packet.Payload.Event) != nil {
			send(result{failure: permanent("writing delivery failed")})
			return
		}
		switch string(packet.ID) {
		case "", "null", "false", "0", `""`:
		default:
			if conn.Ack(ctx, packet.ID) != nil {
				send(result{failure: &failure{message: "websocket disconnected"}})
				return
			}
		}
		if packet.Type == "disconnect" {
			problem := &failure{message: "websocket disconnected"}
			if packet.Reason == "link_disabled" {
				problem = permanent("websocket link_disabled")
			}
			send(result{failure: problem})
			return
		}
		if packet.Type == "events_api" && packet.Payload.Event.Type == "app_mention" {
			send(result{event: packet.Payload.Event})
		}
	}
}

func (l *listener) receive(parent context.Context, ticket string) (int, *failure) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	conn, err := l.dial(ctx, ticket)
	if err != nil {
		return 0, &failure{message: "websocket constructor_error"}
	}
	var recovery <-chan result
	var healthySince time.Time
	recoveredThrough := map[string]string{}
	if l.wakeOnly || l.SocketOnly {
		healthySince = l.now()
		if l.SocketOnly && l.Connected != nil {
			l.Connected(true)
			defer l.Connected(false)
		}
	} else {
		completed := make(chan result, 1)
		recovery = completed
		go func() {
			first, problem := l.history(ctx, recoveredThrough)
			completed <- result{event: first, failure: problem}
		}()
		defer func() {
			cancel()
			if recovery != nil {
				<-recovery
			}
		}()
	}
	packets := make(chan result)
	socketDone := make(chan struct{})
	// The socket reader sees a snapshot. report advances the main cursor at return.
	reader := *l
	reader.cursors = maps.Clone(l.cursors)
	go func() { defer close(socketDone); reader.readSocket(ctx, conn, packets) }()
	defer func() { cancel(); conn.Close(); <-socketDone }()
	var pending event
	var grace <-chan time.Time
	var stopGrace func()
	defer func() {
		if stopGrace != nil {
			stopGrace()
		}
	}()
	schedule := func() {
		if grace == nil && recovery == nil && pending.TS != "" {
			grace, stopGrace = l.after(150 * time.Millisecond)
		}
	}
	disconnected := func(problem *failure) (int, *failure) {
		if !healthySince.IsZero() && l.now().Sub(healthySince) >= 30*time.Second {
			l.failures = 0
		}
		return 0, problem
	}
	for {
		select {
		case <-ctx.Done():
			if recovery != nil {
				return 0, &failure{message: "setup_incomplete"}
			}
			if pending.TS != "" {
				return l.report(pending), nil
			}
			if parent.Err() == context.DeadlineExceeded {
				if _, err := l.out.Write([]byte("timeout\n")); err != nil {
					return l.fail("writing delivery failed"), nil
				}
				return 3, nil
			}
			return l.fail("cancelled"), nil
		case packet := <-packets:
			if packet.failure != nil {
				return disconnected(packet.failure)
			}
			if l.eligible(packet.event) {
				if recovery != nil {
					pending = oldest(pending, packet.event)
				} else if pending.TS == "" {
					pending = packet.event
				}
				schedule()
			}
		case recovered := <-recovery:
			recovery = nil
			if recovered.failure != nil {
				return disconnected(recovered.failure)
			}
			// Commit the high water marks only after every page and
			// every durable delivery succeeded. Socket events were already
			// persisted before ACK, including any older than these marks.
			if len(recoveredThrough) > 0 {
				maps.Copy(l.cursors, recoveredThrough)
				if l.state.Write(l.user, l.cursors) != nil {
					return l.fail("state write failed"), nil
				}
			}
			// History precedes buffered live events on equal timestamps.
			pending = oldest(recovered.event, pending)
			healthySince = l.now()
			if l.Connected != nil {
				l.Connected(true)
				defer l.Connected(false)
			}
			schedule()
		case <-grace:
			return l.report(pending), nil
		}
	}
}
