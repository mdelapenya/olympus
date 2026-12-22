package factory

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"

	"github.com/mdelapenya/olympus/github/examples"
	"github.com/nlnwa/whatwg-url/url"
)

var manifestName = regexp.MustCompile(`^[a-z][a-z0-9-]{1,39}$`)

func RunManifest(args []string, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprintln(stderr, "usage: olympus manifest github APP-SLUG HTTPS-HOMEPAGE | slack BOT-NAME")
		return 2
	}
	if len(args) < 2 || !manifestName.MatchString(args[1]) {
		return usage()
	}
	name := args[1]
	var manifest map[string]any
	switch args[0] {
	case "github":
		if len(args) < 3 {
			return usage()
		}
		homepage, ok := manifestHomepage(args[2])
		if !ok {
			return usage()
		}
		permissions, err := examples.GitHubPermissions()
		if err != nil || len(permissions) == 0 {
			return usage()
		}
		manifest = map[string]any{
			"name": name, "url": homepage,
			"description":         "Repository identity for a software factory agent.",
			"public":              false,
			"hook_attributes":     map[string]any{"url": homepage, "active": false},
			"default_permissions": permissions,
			"default_events":      []string{},
		}
	case "slack":
		manifest = map[string]any{
			"display_information": map[string]any{"name": name, "description": "Software factory coordination bot."},
			"features":            map[string]any{"bot_user": map[string]any{"display_name": name, "always_online": false}},
			"oauth_config": map[string]any{"scopes": map[string]any{
				"bot": []string{"app_mentions:read", "channels:history", "groups:history", "chat:write"},
			}},
			"settings": map[string]any{
				"socket_mode_enabled": true, "org_deploy_enabled": false, "token_rotation_enabled": false,
				"event_subscriptions": map[string]any{"bot_events": []string{"app_mention"}},
			},
		}
	default:
		return usage()
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(manifest); err != nil {
		return usage()
	}
	return 0
}

func manifestHomepage(raw string) (string, bool) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme() != "https" || parsed.Username() != "" || parsed.Password() != "" {
		return "", false
	}
	return parsed.Href(false), true
}
