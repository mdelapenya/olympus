package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/mdelapenya/olympus/internal/wake"
)

func (s *Server) listener(private bool) *http.Server {
	cfg := &tls.Config{Certificates: []tls.Certificate{s.cert}, MinVersion: tls.VersionTLS13}
	handler := s.webhookRequest
	if private {
		cfg.ClientCAs = s.ca
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		handler = s.consume
	}
	return &http.Server{
		TLSConfig: cfg,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			defer cancel()
			handler(w, r.WithContext(ctx))
		}),
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       8 * time.Second,
		WriteTimeout:      9 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
}

func (s *Server) fence() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	close(s.changed)
	s.changed = make(chan struct{})
}

// Serve binds both sockets before accepting deliveries. Run once per Load.
func (s *Server) Serve(ctx context.Context, store wake.Store) error {
	pub, err := net.Listen("tcp", s.webhook)
	if err != nil {
		return err
	}
	defer pub.Close()
	priv, err := net.Listen("tcp", s.consumer)
	if err != nil {
		return err
	}
	defer priv.Close()
	s.store = store
	ingress, consumer := s.listener(false), s.listener(true)
	results := make(chan error, 2)
	go func() { results <- ingress.ServeTLS(pub, "", "") }()
	go func() { results <- consumer.ServeTLS(priv, "", "") }()

	ticking := time.NewTicker(time.Hour)
	defer ticking.Stop()
	for {
		select {
		case <-ctx.Done():
		case err = <-results:
		case <-ticking.C:
			prune, cancel := context.WithTimeout(ctx, 5*time.Second)
			if store.Prune(prune, time.Now().UTC().Add(-7*24*time.Hour)) != nil {
				log.Print("receipt pruning failed")
			}
			cancel()
			continue
		}
		break
	}
	s.fence()
	drain, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	return errors.Join(err, ingress.Shutdown(drain), consumer.Shutdown(drain))
}
