package supervisor

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/privatejson"
)

func TestImplementationHandoff(t *testing.T) {
	for _, direct := range []bool{false, true} {
		f := setup()
		p := policy()
		p.GuestAPI = true
		p.Role = "engineer"
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		grant := implementationGrant{Repo: p.Repo, Author: p.Handle, Issue: 42, Sender: p.Sender, Branch: "main", Request: "110.1"}
		ping := message{User: p.Sender, Ts: "110.1", Text: "<@U2> leave #43 to the other engineer and continue #42"}
		if direct {
			grant.Request = ""
			grant.Since = "100.0"
			ping.Text = "<@U2> implement <https://github.com/sample/service/issues/42>"
		}
		cfg := mentionConfig{Since: "100.0", SourceBranch: "main"}
		if privatejson.Write(filepath.Join(dir, "mentions.json"), cfg, 0600) != nil || privatejson.Write(filepath.Join(dir, "author-handoff.json"), grant, 0600) != nil {
			t.Fatal("config")
		}
		owner := "other"
		svc := service{p, "github", "bot", "bot", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/graphql":
				return response(`{"data":{"viewer":{"login":"reader"}}}`), nil
			case "/api/auth.test":
				return response(`{"ok":true,"team_id":"T1","user_id":"U2"}`), nil
			case "/api/conversations.history", "/api/conversations.replies":
				b, _ := json.Marshal(map[string]any{"ok": true, "messages": []message{ping}})
				return response(string(b)), nil
			case "/repos/sample/service/issues/42":
				return response(`{"number":42,"state":"open","title":"feature","body":"sample","labels":[{"name":"owner:` + owner + `"}]}`), nil
			case "/repos/sample/service/issues/42/comments":
				return response("[]"), nil
			case "/repos/sample/service/git/ref/heads/main":
				return response(`{"object":{"sha":"` + head + `"}}`), nil
			}
			t.Fatal(req.URL)
			return nil, invalid
		})}}
		e := f.restart()
		e.Policy = p
		e.authorGrant = &grant
		if direct {
			if err := e.receive(t.Context(), svc, cfg, inbox{}); err != nil || e.Mentions[ping.Ts].Phase != "queued" {
				t.Fatal(err, e.Mentions)
			}
		} else {
			id := key("mention", p.Workspace, p.Channel, p.Bot, ping.Ts)
			e.Mentions = map[string]*Mention{ping.Ts: {Job: Job{Request: ping.Ts, Thread: ping.Ts, Execution: id, Phase: "complete", Verdict: "HANDOFF"}, Routing: "no matching assignment", Actor: ping.User, Digest: key(ping.User, ping.Text)}}
			e.Writes[key(id, "reply")] = "sent"
			if err := e.save(); err != nil {
				t.Fatal(err)
			}
		}
		b := bridge{filepath.Join(dir, "connect-author")}
		if err := os.WriteFile(b.path, []byte(`#!/bin/sh
set -eu
read -r request
id=$(printf '%s' "$request"|sed -n 's/.*"Execution":"\([^"]*\)".*/\1/p')
printf '"%s"\n' "$id"
read -r release
test "$release" = "\"$id\""
echo ran >> "$HOME/calls"
echo '{"Verdict":"`+base+`","Body":"private checked patch"}'
`), 0700); err != nil {
			t.Fatal(err)
		}
		tick := func() error { return f.restart().handoff(t.Context(), svc, dir, b) }
		if err := tick(); !errors.Is(err, changed) || len(f.events) != 0 {
			t.Fatal(err, f.events)
		}
		owner = p.Handle
		original := ping.Text
		ping.Text += " edited"
		if err := tick(); !errors.Is(err, changed) || len(f.events) != 0 {
			t.Fatal(err, f.events)
		}
		ping.Text = original
		for range 3 {
			if err := tick(); err != nil {
				t.Fatal(err)
			}
		}
		e = f.restart()
		j := e.Implementations[42]
		calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
		if j == nil || j.Phase != "complete" || e.Mentions[ping.Ts].Phase != "complete" || e.Runs != 1 || string(calls) != "ran\n" || strings.Contains(string(f.disk), "private checked patch") {
			t.Fatal(j, f.events, e.Runs, string(calls))
		}
		var patch result
		if readPrivate(filepath.Join(dir, "implementations", j.Execution+".json"), &patch) != nil || key(patch) != j.PublicationDigest {
			t.Fatal("missing local patch")
		}
	}
}
