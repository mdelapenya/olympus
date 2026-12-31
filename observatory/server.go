package observatory

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor"
)

//go:embed web/index.html web/demo.js web/browse.js web/app.js web/style.css web/islands.png web/sky.png
var embeddedWeb embed.FS

var webAssets = map[string]string{
	"/index.html":  "text/html",
	"/demo.js":     "text/javascript",
	"/browse.js":   "text/javascript",
	"/app.js":      "text/javascript",
	"/style.css":   "text/css",
	"/islands.png": "image/png",
	"/sky.png":     "image/png",
}

var (
	readRoute    = regexp.MustCompile(`^/read/([A-Za-z0-9_-]+)/([a-z]+)/([0-9]+)/([0-9]+)$`)
	profileRoute = regexp.MustCompile(`^/(soul|portrait)/([^/]+)$`)
	decimal      = regexp.MustCompile(`^[0-9]+$`)
)

type ServerConfig struct {
	SupervisorReport            string
	Demo                        bool
	ProfilesRoot, ReaderKeyFile string
	Login                       bool
	ReadActivity                func(context.Context, string, string, int64, int64) (json.RawMessage, error)
}

type Server struct {
	config                    ServerConfig
	port                      string
	secret                    string
	ticket, session           string
	ticketUntil, sessionUntil time.Time

	mu           sync.Mutex
	members      map[string]uint64
	generation   uint64
	latest       []byte
	viewerChange chan struct{}
	viewerEpoch  uint64 // zero for servers without an audience-aware collector
	clients      map[chan []byte]struct{}
}

func NewServer(config ServerConfig, port int) (*Server, error) {
	s := &Server{viewerChange: make(chan struct{}, 1), config: config, port: strconv.Itoa(port), clients: make(map[chan []byte]struct{})}
	if !config.Demo && config.ReaderKeyFile != "" {
		var err error
		s.secret, err = loadReaderKey(config.ReaderKeyFile)
		if err != nil {
			return nil, fmt.Errorf("reader key unavailable")
		}
	}
	if config.Login && !config.Demo {
		s.ticket = randomToken()
		s.ticketUntil = time.Now().Add(5 * time.Minute)
	}
	return s, nil
}

func (s *Server) audienceState() (bool, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.viewerEpoch == 0 {
		s.viewerEpoch = 1
	}
	return len(s.clients) > 0, s.viewerEpoch
}
func (s *Server) notifyViewers() {
	select {
	case s.viewerChange <- struct{}{}:
	default:
	}
}
func (s *Server) removeViewer(queue chan []byte) {
	if _, ok := s.clients[queue]; !ok {
		return
	}
	delete(s.clients, queue)
	if len(s.clients) == 0 {
		s.notifyViewers()
	}
}

func (s *Server) Publish(snapshot Snapshot) {
	var report *supervisor.Report
	if !s.config.Demo && s.config.SupervisorReport != "" {
		report = supervisor.ReadReport(s.config.SupervisorReport)
	}
	data, err := json.Marshal(struct {
		Snapshot
		Supervision *supervisor.Report `json:"supervision,omitempty"`
		Reader      bool               `json:"reader"`
		LinkOnly    bool               `json:"linkOnly,omitempty"`
	}{snapshot, report, s.readerEnabled(), s.readerEnabled() && s.secret == ""})
	if err != nil {
		return
	}
	frame := append(append([]byte("data: "), data...), '\n', '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	// An idle sample can finish while the first viewer is waiting for a fresh roster.
	if snapshot.viewerEpoch != 0 && snapshot.viewerEpoch != s.viewerEpoch {
		return
	}
	s.generation++
	members := make(map[string]uint64, len(snapshot.Agents))
	for _, agent := range snapshot.Agents {
		token := s.members[agent.Name]
		if token == 0 {
			token = s.generation
		}
		members[agent.Name] = token
	}
	s.members, s.latest = members, frame
	for queue := range s.clients {
		select {
		case queue <- frame:
		default:
			s.removeViewer(queue)
			close(queue)
		}
	}
}

func (s *Server) member(name string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.members[name]
}

func (s *Server) memberResponse(w http.ResponseWriter, r *http.Request, name string, token uint64, mime string, data []byte) {
	s.mu.Lock()
	if r.Context().Err() != nil {
		s.mu.Unlock()
		return
	}
	if token == 0 || s.members[name] != token {
		s.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", mime)
	w.WriteHeader(http.StatusOK)
	s.mu.Unlock()
	_, _ = w.Write(data)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	target := r.RequestURI
	origin := r.Header.Values("Origin")
	site := r.Header.Get("Sec-Fetch-Site")
	if (r.Method != http.MethodGet && !(target == "/login" && r.Method == http.MethodPost)) ||
		(r.Host != "127.0.0.1:"+s.port && r.Host != "localhost:"+s.port) ||
		len(origin) > 1 || (len(origin) == 1 && origin[0] != "" && origin[0] != "http://"+r.Host) ||
		(site == "cross-site" && target != "/") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if target == "/login" && r.Method == http.MethodPost {
		s.login(w, r)
		return
	}
	if strings.HasPrefix(target, "/read/") {
		s.serveRead(w, r)
		return
	}
	if match := profileRoute.FindStringSubmatch(target); match != nil {
		token := s.member(match[2])
		if !s.config.Demo && token != 0 && exactHeader(r, "Sec-Fetch-Site", "same-origin") {
			image := match[1] == "portrait"
			if data, ok := readProfile(s.config.ProfilesRoot, match[2], image); ok && len(data) > 0 {
				mime := "text/plain; charset=utf-8"
				if image {
					mime = "image/png"
				} else {
					data = bytes.ToValidUTF8(data, []byte("\uFFFD"))
				}
				s.memberResponse(w, r, match[2], token, mime, data)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if target == "/events" {
		s.serveEvents(w, r)
		return
	}
	if target == "/" {
		target = "/index.html"
	}
	mime, ok := webAssets[target]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	data, err := embeddedWeb.ReadFile("web" + target)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if s.config.Demo && target == "/index.html" {
		data = bytes.Replace(data, []byte(`<html lang="en">`), []byte(`<html lang="en" data-demo>`), 1)
	}
	h.Set("Content-Type", mime)
	_, _ = w.Write(data)
}

func exactHeader(r *http.Request, name, value string) bool {
	values := r.Header.Values(name)
	return len(values) == 1 && values[0] == value
}

func readerKind(kind string) bool {
	switch kind {
	case "threads", "thread", "session", "turn", "subagent", "tool", "children":
		return true
	}
	return false
}

func parseSafeDecimal(raw string) (int64, bool) {
	n, err := strconv.ParseInt(raw, 10, 54)
	return n, err == nil && decimal.MatchString(raw)
}

func (s *Server) serveRead(w http.ResponseWriter, r *http.Request) {
	match := readRoute.FindStringSubmatch(r.RequestURI)
	if !s.readerEnabled() || match == nil || !exactHeader(r, "Sec-Fetch-Site", "same-origin") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	name, kind := match[1], match[2]
	token := s.member(name)
	if token == 0 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 || !s.authorized(auth[0]) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	ref, refOK := parseSafeDecimal(match[3])
	page, pageOK := parseSafeDecimal(match[4])
	if !readerKind(kind) || !refOK || !pageOK || s.config.ReadActivity == nil || s.member(name) != token || r.Context().Err() != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	data, err := s.config.ReadActivity(r.Context(), name, kind, ref, page)
	if err != nil || len(data) > 8*1024*1024 || !json.Valid(data) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	s.memberResponse(w, r, name, token, "application/json", data)
}

func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request) {
	queue := make(chan []byte, 1)
	s.mu.Lock()
	s.clients[queue] = struct{}{}
	if len(s.clients) == 1 {
		if s.viewerEpoch != 0 {
			s.viewerEpoch++
			s.latest = nil
		}
		s.notifyViewers()
	}
	first := s.latest
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.removeViewer(queue)
		s.mu.Unlock()
	}()
	if len(first) == 0 {
		first = []byte(": starting\n\n")
	}
	w.Header().Set("Content-Type", "text/event-stream")
	controller := http.NewResponseController(w)
	write := func(frame []byte) bool {
		if err := controller.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
			return false
		}
		if _, err := w.Write(frame); err != nil || controller.Flush() != nil {
			return false
		}
		return controller.SetWriteDeadline(time.Time{}) == nil
	}
	if !write(first) {
		return
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case frame, ok := <-queue:
			if !ok || !write(frame) {
				return
			}
		}
	}
}
