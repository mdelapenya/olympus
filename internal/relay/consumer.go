package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/mdelapenya/olympus/internal/wake"
)

// binding must be called under mu. A reused connection may outlive its
// certificate or straddle shutdown, so handshake checks alone don't suffice.
func (s *Server) binding(r *http.Request) *host {
	if s.closed || r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		return nil
	}
	chain := r.TLS.VerifiedChains[0]
	now := time.Now()
	for _, cert := range chain {
		if now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
			return nil
		}
	}
	fingerprint := sha256.Sum256(chain[0].Raw)
	return s.hosts[hex.EncodeToString(fingerprint[:])]
}

func (h *host) check(items []wake.Item) int {
	if items == nil || len(items) > wake.PageSize {
		return 400
	}
	for _, i := range items {
		if !nameRE.MatchString(i.Observer) || i.InstallationID <= 0 || i.RepositoryID <= 0 ||
			(i.Kind != wake.PR && i.Kind != wake.Issue) || i.Number <= 0 || i.Generation <= 0 || i.FirstPending.IsZero() {
			return 400
		}
		if !slices.Contains(h.Routes, route{i.Observer, i.InstallationID, i.RepositoryID}) {
			return 403
		}
	}
	return 0
}

func (s *Server) consume(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.mu.Lock()
	h := s.binding(r)
	s.mu.Unlock()
	if h == nil {
		w.WriteHeader(403)
		return
	}
	switch r.URL.EscapedPath() {
	case "/v1/dirty":
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(q) > 0 && (len(q) != 1 || len(q["after"]) != 1) {
			w.WriteHeader(400)
			return
		}
		s.poll(w, r, h, q.Get("after"))
	case "/v1/ack":
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		w.WriteHeader(s.ack(w, r, h))
	default:
		w.WriteHeader(404)
	}
}

func (s *Server) ack(w http.ResponseWriter, r *http.Request, h *host) int {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	var b wake.Batch
	if err != nil || r.URL.RawQuery != "" || strict(raw, &b) != nil || b.Version != wake.Version || !validHash(b.Epoch) {
		return 400
	}
	if object(raw)["next"] == nil {
		return 400
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.binding(r) != h || h.Epoch != b.Epoch {
		return 403
	}
	if code := h.check(b.Items); code != 0 {
		return code
	}
	if s.store.Ack(r.Context(), h.Name, b.Items) != nil {
		return 503
	}
	return 204
}

func (s *Server) poll(w http.ResponseWriter, r *http.Request, h *host, after string) {
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	wait := after == ""
	for {
		s.mu.Lock()
		batch, changed, code := s.selectBatch(r, h, after)
		s.mu.Unlock()
		if code != 0 {
			w.WriteHeader(code)
			return
		}
		if !wait || len(batch.Items) > 0 {
			data, err := json.Marshal(batch)
			if err != nil {
				w.WriteHeader(503)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write(data)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-timer.C:
			wait = false
		}
	}
}

func (s *Server) selectBatch(r *http.Request, h *host, after string) (wake.Batch, <-chan struct{}, int) {
	var b wake.Batch
	if s.binding(r) != h {
		return b, nil, 403
	}
	items, next, err := s.store.Pending(r.Context(), h.Name, after, wake.PageSize)
	if err == nil && len(items) == 0 && after != "" {
		items, next, err = s.store.Pending(r.Context(), h.Name, "", wake.PageSize)
	}
	if err != nil {
		return b, nil, 503
	}
	if items == nil {
		items = []wake.Item{}
	}
	if s.binding(r) != h {
		return b, nil, 403
	}
	if code := h.check(items); code != 0 {
		return b, nil, code
	}
	for i := range items {
		items[i].FirstPending = items[i].FirstPending.UTC()
	}
	return wake.Batch{Version: wake.Version, Epoch: h.Epoch, Items: items, Next: next}, s.changed, 0
}
