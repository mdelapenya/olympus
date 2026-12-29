package slackpost

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPingByHandle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".local", "state", "olympus")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ping.json"), []byte(`{"Workspace":"T1","Channel":"C1","Member":"writer","Users":{"writer":"U1","reader":"U2","peer":"U3"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	posts := 0
	me := "U1"
	client := &http.Client{Transport: transport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "Bearer test" {
			t.Fatal("auth")
		}
		body := `{"ok":true,"user_id":"` + me + `","team_id":"T1"}`
		if req.URL.Path == "/api/chat.postMessage" {
			var m map[string]any
			if json.NewDecoder(req.Body).Decode(&m) != nil || m["channel"] != "C1" || m["text"] != "<@U2> Please review #42" || m["mrkdwn"] != true {
				t.Fatal(m)
			}
			posts++
			body = `{"ok":true,"ts":"101.1"}`
		} else if req.URL.Path != "/api/auth.test" {
			t.Fatal(req.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	ping := func(args ...string) int {
		out.Reset()
		return Ping(t.Context(), args, &out, &diag, Dependencies{Token: "test", Client: client})
	}
	if ping("--dry-run", "reader", "handoff") != 0 || out.String() != "<@U2> handoff\n" || posts != 0 {
		t.Fatal(out.String())
	}
	if ping("--dry-run", "reader,@Peer", "review", "42") != 0 || out.String() != "<@U2> <@U3> Please review #42\n" {
		t.Fatal(out.String())
	}
	for _, bad := range []string{"reader,unknown", "reader,writer", "reader,@Reader", "reader,"} {
		if ping(bad, "hi") == 0 || posts != 0 {
			t.Fatal(bad)
		}
	}
	if ping("@Reader", "review", "42") != 0 || posts != 1 || out.String() != "101.1\n" {
		t.Fatal(out.String(), diag.String())
	}
	me = "U3"
	if ping("reader", "hello") == 0 || ping("reader", "<@U4>") == 0 || ping("unknown", "hello") == 0 || ping("writer", "hi") == 0 || posts != 1 {
		t.Fatal("misrouted ping")
	}
}
