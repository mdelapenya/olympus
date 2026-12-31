package teamlan

import (
	"context"
	"io"
	"net"
	"time"

	"github.com/hashicorp/yamux"
)

func muxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.StreamOpenTimeout = 10 * time.Second
	cfg.StreamCloseTimeout = 10 * time.Second
	return cfg
}

// The daemon owns one authenticated SSH process per route. Only a health
// check may create it. A client can never start SSH or select its target.
type tunnel struct {
	session *yamux.Session
	stop    context.CancelFunc
}

func (t *tunnel) close() {
	if t.session != nil {
		t.stop()
		t.session.Close()
		t.session = nil
	}
}

func (t *tunnel) refresh(ctx context.Context, m Member, r route, connect dialer) error {
	check, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if m.Ready(check) != nil {
		return unavailable
	}
	if t.session == nil {
		run, stop := context.WithCancel(ctx)
		c, err := connect(run, r)
		if err != nil {
			stop()
			return err
		}
		s, err := yamux.Client(c, muxConfig())
		if err != nil {
			stop()
			c.Close()
			return err
		}
		t.session, t.stop = s, stop
	}
	return probe(check, openStream(t.session), r)
}

func openStream(s *yamux.Session) dialer {
	return func(ctx context.Context, _ route) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return s.Open()
	}
}

type stdio struct {
	io.ReadCloser
	io.Writer
}

// ServeTunnel runs in the foreground on the guest. Stream discovers and
// verifies a new loopback connection for every client, including probes.
func ServeTunnel(ctx context.Context, expected string, in io.ReadCloser, out io.Writer) error {
	if !identity.MatchString(expected) {
		return unavailable
	}
	return serve(ctx, stdio{in, out}, func(ctx context.Context, c net.Conn) { Stream(ctx, expected, c, c) })
}

func serve(ctx context.Context, conn io.ReadWriteCloser, handle func(context.Context, net.Conn)) error {
	s, err := yamux.Server(conn, muxConfig())
	if err != nil {
		return err
	}
	defer s.Close()
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	slots := make(chan struct{}, 33) // 32 clients plus the daemon probe
	for {
		c, err := s.AcceptStreamWithContext(run)
		if err != nil {
			return err
		}
		select {
		case slots <- struct{}{}:
			go func() {
				defer func() { <-slots }()
				defer c.Close()
				handle(run, c)
			}()
		default:
			c.Close()
		}
	}
}
