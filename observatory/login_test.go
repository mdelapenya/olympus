package observatory

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLogin(t *testing.T) {
	cfg, _, err := parseServe([]string{"--mapping", "local.json", "--login"})
	if err != nil || !cfg.Login {
		t.Fatal(err)
	}
	cfg.ReaderKeyFile = ""
	cfg.ReadActivity = func(context.Context, string, string, int64, int64) (json.RawMessage, error) {
		return json.RawMessage("{}"), nil
	}
	s, err := NewServer(cfg, 7777)
	if err != nil {
		t.Fatal(err)
	}
	s.Publish(Snapshot{Agents: []View{{Name: "A"}}})
	ticket := s.ticket
	if ticket == "" || strings.Contains(string(s.latest), ticket) {
		t.Fatal("missing or exposed ticket")
	}
	const origin = "http://127.0.0.1:7777"
	const read = "/read/A/threads/0/0"
	check := func(method, path, from, token string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.Host = "127.0.0.1:7777"
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("Origin", from)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: %d", method, path, w.Code)
		}
		return w.Body.String()
	}
	check("GET", read, origin, ticket, 403)
	check("POST", "/login", "https://example.com", ticket, 403)
	check("POST", "/login", origin, "bad", 403)
	session := check("POST", "/login", origin, ticket, 200)
	if session == ticket || !readerKeyPattern.MatchString(session) {
		t.Fatal("invalid session")
	}
	check("POST", "/login", origin, ticket, 403)
	check("GET", read, origin, session, 200)
	s.sessionUntil = time.Now()
	check("GET", read, origin, session, 403)
	s.ticket = ticket
	s.ticketUntil = time.Now()
	check("POST", "/login", origin, ticket, 403)
	for _, cfg := range []ServerConfig{{Demo: true, Login: true}, {}} {
		s, err = NewServer(cfg, 7777)
		if err != nil || s.ticket != "" || s.readerEnabled() {
			t.Fatal("unexpected reader")
		}
	}
}
