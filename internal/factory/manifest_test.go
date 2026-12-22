package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestManifestGitHub(t *testing.T) {
	provider, err := os.ReadFile("../../github/examples/provider.json")
	if err != nil {
		t.Fatal(err)
	}
	var profile map[string]any
	if err := json.Unmarshal(provider, &profile); err != nil {
		t.Fatal(err)
	}

	const homepage = "https://example.com/factory/?name=Mar%C3%ADa&a=%2f&a=hello%20world&quoted=%27%22%3C%3E+%ZZ#install"
	assertManifest(t, []string{"github", "example-builder", "HTTPS://Example.COM:0443/a/../factory/?name=María&a=%2f&a=hello world&quoted='\"<>+%ZZ#install", "ignored"}, map[string]any{
		"name": "example-builder", "url": homepage,
		"description": "Repository identity for a software factory agent.", "public": false,
		"hook_attributes":     map[string]any{"url": homepage, "active": false},
		"default_permissions": profile["permissions"], "default_events": []any{},
	})
}

func TestManifestSlack(t *testing.T) {
	assertManifest(t, []string{"slack", "example-builder", "ignored"}, map[string]any{
		"display_information": map[string]any{"name": "example-builder", "description": "Software factory coordination bot."},
		"features":            map[string]any{"bot_user": map[string]any{"display_name": "example-builder", "always_online": false}},
		"oauth_config": map[string]any{"scopes": map[string]any{
			"bot": []any{"app_mentions:read", "channels:history", "groups:history", "chat:write"},
		}},
		"settings": map[string]any{
			"socket_mode_enabled": true, "org_deploy_enabled": false, "token_rotation_enabled": false,
			"event_subscriptions": map[string]any{"bot_events": []any{"app_mention"}},
		},
	})
}

func assertManifest(t *testing.T, args []string, want map[string]any) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	run := func() string {
		stdout.Reset()
		code := Run(context.Background(), append([]string{"manifest"}, args...), nil, &stdout, &stderr, Deps{})
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("exit %d, stderr %q", code, &stderr)
		}
		return stdout.String()
	}
	first := run()
	if first != run() || !strings.HasSuffix(first, "\n") {
		t.Fatalf("expected deterministic JSON followed by a newline, got %q", first)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(first), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %s, want %#v", first, want)
	}
}

func TestManifestUsage(t *testing.T) {
	for _, args := range [][]string{
		{}, {"unknown", "example-builder"}, {"slack"}, {"slack", "bad name"}, {"slack", "A-b"},
		{"slack", "a"}, {"slack", strings.Repeat("a", 41)}, {"github", "ab"},
		{"github", "ab", "http://example.com"}, {"github", "ab", "https://"},
		{"github", "ab", "https://user:credential@example.com"}, {"github", "ab", "https://example.com:65536"},
		{"github", "ab", "https://999.999.999.999"},
	} {
		var stdout, stderr bytes.Buffer
		code := Run(context.Background(), append([]string{"manifest"}, args...), nil, &stdout, &stderr, Deps{})
		if code != 2 || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), "usage: olympus manifest") || strings.Contains(stderr.String(), "credential") {
			t.Errorf("args %q: exit %d, stdout %q, stderr %q", args, code, &stdout, &stderr)
		}
	}
}

type manifestFailingWriter struct{}

func (manifestFailingWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func TestManifestOutputFailure(t *testing.T) {
	if code := RunManifest([]string{"slack", "ab"}, manifestFailingWriter{}, io.Discard); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
}

func TestManifestHomepagePreservesEscapes(t *testing.T) {
	// Expected values follow Node's new URL(input).href serialization.
	for _, test := range []struct{ input, want string }{
		{"https://example.com/café%2Ffactory", "https://example.com/caf%C3%A9%2Ffactory"},
		{"https://example.com/[]^|{café}%3f/parent/%2E%2e/a%23b", "https://example.com/[]^|%7Bcaf%C3%A9%7D%3f/a%23b"},
		{"https://example.com/mañana%2f?a=é&a=%26&other=x+y#niño%2F#fin", "https://example.com/ma%C3%B1ana%2f?a=%C3%A9&a=%26&other=x+y#ni%C3%B1o%2F#fin"},
		{"https://%65xample.com", "https://example.com/"},
		{"https://[::ffff:192.0.2.1]", "https://[::ffff:c000:201]/"},
		{"https://bücher.example", "https://xn--bcher-kva.example/"},
		{"https://example.com/?#", "https://example.com/?#"},
	} {
		t.Run(test.input, func(t *testing.T) {
			var output bytes.Buffer
			if code := RunManifest([]string{"github", "ab", test.input}, &output, io.Discard); code != 0 {
				t.Fatalf("exit %d, want 0", code)
			}
			var manifest struct {
				URL  string
				Hook struct{ URL string } `json:"hook_attributes"`
			}
			if err := json.Unmarshal(output.Bytes(), &manifest); err != nil {
				t.Fatal(err)
			}
			if manifest.URL != test.want || manifest.Hook.URL != test.want {
				t.Fatalf("URLs %q and %q, want %q", manifest.URL, manifest.Hook.URL, test.want)
			}
		})
	}
}
