package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/privatejson"
)

func TestExpiredReviewTransfer(t *testing.T) {
	for _, test := range []string{"expired", "renewed", "wrong task", "different owner", "live", "cached", "raced", "lost response", "other close"} {
		t.Run(test, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("PATH", dir)
			if err := privatejson.Write(filepath.Join(dir, ".beads", "metadata.json"), map[string]string{"dolt_mode": "server"}, 0600); err != nil {
				t.Fatal(err)
			}
			script := `#!/bin/sh
case "$1" in
show) echo '[{"id":"review-id","status":"in_progress","assignee":"reader","description":"id","revision":"r1","lease_expires_at":"2020-01-01T00:00:00Z"}]' ;;
close) test "$3" = --if-revision && test "$4" = r1 || exit 2
echo closed > "$HOME/closed" ;;
*) exit 2;;
esac`
			switch test {
			case "renewed":
				script = strings.Replace(script, "2020-", "2999-", 1)
			case "wrong task":
				script = strings.Replace(script, `"description":"id"`, `"description":"other"`, 1)
			case "different owner":
				script = strings.Replace(script, "reader", "other", 1)
			case "raced":
				script = strings.Replace(script, "echo closed", "exit 1; echo closed", 1)
			case "lost response", "other close":
				reason := transferReason
				if test == "other close" {
					reason = "another action"
				}
				script = strings.Replace(script, `"status":"in_progress"`, `"status":"closed","close_reason":"`+reason+`"`, 1)
			}
			if err := os.WriteFile(filepath.Join(dir, "bd"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			b := beads{dir, "reader"}
			probes := 0
			err := b.transferExpired(t.Context(), Job{Execution: "id", Bead: "review-id"}, func() error {
				probes++
				if test == "live" || test == "cached" {
					return interrupted
				}
				return nil
			})
			_, stat := os.Stat(filepath.Join(dir, "closed"))
			if (err == nil) != (test == "expired" || test == "lost response") || (stat == nil) != (test == "expired") {
				t.Fatal(err, stat)
			}
			if test == "renewed" && probes != 0 || test == "raced" && !errors.Is(err, ownership) {
				t.Fatal(probes, err)
			}
		})
	}
}

func TestSecondaryNativeTicket(t *testing.T) {
	p, routes := extraReviewPolicy(t)
	dir := t.TempDir()
	other := routes["sample/tools"]
	c := reviewEnrollment{Member: p.Handle, Repo: p.Repo, Root: "/review", TeamDir: "/team", Since: "12.0", Repositories: map[string]string{other.Repo: "10.0"}}
	write := func(name string, v any) {
		if err := privatejson.Write(filepath.Join(dir, name), v, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("review-sessions.json", c)
	write("review-repositories.json", map[string][]Candidate{other.Repo: {{Login: other.Author, Bot: other.Sender}}})
	g := c.secondary(other).grant(other, 91, head, other.Sender, "11.0")
	if !strings.HasPrefix(g.Workdir, "/review/sample/tools/") {
		t.Fatal(g)
	}
	ticket := sessionTicket{Review: &g, Event: head, Author: other.Author}
	if _, err := ticketGrant(dir, p, ticket); err != nil {
		t.Fatal(err)
	}
	ticket.Author = "stranger"
	if _, err := ticketGrant(dir, p, ticket); err == nil {
		t.Fatal("unapproved author")
	}
	ticket.Author = other.Author
	write("review-repositories.json", map[string][]Candidate{})
	if _, err := ticketGrant(dir, p, ticket); err == nil {
		t.Fatal("revoked repository")
	}
}
