package factory

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func providerFixture(t *testing.T) (GitHubConfig, *rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	cfg := GitHubConfig{false, "example-org", 1, 2, "example-bot", []string{"example-service"}, map[string]string{"contents": "read", "metadata": "read"}}
	return cfg, key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

func TestProviderValidation(t *testing.T) {
	config := GitHubConfig{false, "example-org", 1, 2, "example-bot", []string{"example-service"}, map[string]string{"contents": "read", "metadata": "read"}}
	if err := validateGitHubConfig(config); err != nil {
		t.Fatal(err)
	}
	config.Permissions["administration"] = "write"
	if validateGitHubConfig(config) == nil {
		t.Error("accepted extra privilege")
	}
	delete(config.Permissions, "administration")
	config.Repositories = append(config.Repositories, "Example-Service")
	if validateGitHubConfig(config) == nil {
		t.Error("accepted case-insensitive duplicate")
	}
}

func TestProviderScopedToken(t *testing.T) {
	config, key, keyPEM := providerFixture(t)
	const token = "fixture-only-not-a-real-token"
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const mint = "/app/installations/2/access_tokens"
	const repos = "/installation/repositories?per_page=100"
	replies := map[string]string{
		"/app":                 `{"id":1,"slug":"example-bot"}`,
		"/app/installations/2": `{"id":2,"app_id":1,"app_slug":"example-bot","repository_selection":"selected","suspended_at":null,"account":{"type":"Organization","login":"example-org"}}`,
		mint:                   `{"token":"` + token + `","expires_at":"2026-01-01T01:00:00Z","permissions":{"contents":"read","metadata":"read"}}`,
		repos:                  `{"total_count":1,"repositories":[{"full_name":"example-org/example-service"}]}`,
	}
	for _, tc := range []struct{ name, path, old, replacement string }{
		{name: "valid"},
		{"wrong account type", "/app/installations/2", "Organization", "User"},
		{"wrong app", "/app", "example-bot", "wrong"},
		{"all repositories", "/app/installations/2", "selected", "all"},
		{"suspended", "/app/installations/2", "null", `"2025-01-01"`},
		{"extra privilege", mint, `"contents":"read"`, `"contents":"write"`},
		{"expired", mint, "01:00:00Z", "00:00:00Z"},
		{"wrong repository", repos, "example-org", "other-org"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			s := Service{Clock: func() time.Time { return now }, HTTPClient: &http.Client{Transport: onboardTransport(func(req *http.Request) (*http.Response, error) {
				path := req.URL.RequestURI()
				calls = append(calls, path)
				auth := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
				if path == "/app" {
					parts := strings.Split(auth, ".")
					if len(parts) != 3 {
						t.Fatal("expected app JWT")
					}
					claims, claimErr := base64.RawURLEncoding.DecodeString(parts[1])
					signature, sigErr := base64.RawURLEncoding.DecodeString(parts[2])
					digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
					var decoded struct{ Iss string }
					if claimErr != nil || sigErr != nil || json.Unmarshal(claims, &decoded) != nil || decoded.Iss != "1" ||
						rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], signature) != nil {
						t.Fatal("invalid app JWT")
					}
				}
				if path == mint {
					var body struct {
						Repositories []string
						Permissions  map[string]string
					}
					if req.Method != "POST" || json.NewDecoder(req.Body).Decode(&body) != nil ||
						!reflect.DeepEqual(body.Repositories, config.Repositories) ||
						!reflect.DeepEqual(body.Permissions, map[string]string{"contents": "read"}) {
						t.Fatal("invalid token request scope")
					}
				}
				if path == repos && auth != token {
					t.Fatal("missing installation token")
				}
				reply, exists := replies[path]
				if !exists {
					t.Fatal("unexpected provider endpoint")
				}
				if tc.path == path {
					reply = strings.Replace(reply, tc.old, tc.replacement, 1)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
			})}}
			got, err := s.IssueToken(context.Background(), config, keyPEM)
			if tc.path == "" {
				if err != nil || got != token || !reflect.DeepEqual(calls, []string{"/app", "/app/installations/2", mint, repos}) {
					t.Fatalf("scoped issuance failed: %v, calls %v", err, calls)
				}
			} else if err == nil || got != "" {
				t.Fatal("accepted unsafe response")
			}
		})
	}
}

func TestManualProviderInstall(t *testing.T) {
	config, _, key := providerFixture(t)
	root, err := canonicalPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	configPath, keyPath := filepath.Join(root, "config.json"), filepath.Join(root, "key.pem")
	destination := filepath.Join(root, "provider's files")
	if err := writeEnrollmentJSON(configPath, config); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, key, 0o600); err != nil {
		t.Fatal(err)
	}
	paths := []string{configPath, keyPath, destination}
	var out bytes.Buffer
	if err := installManualProvider(paths, &out); err != nil || out.String() != filepath.Join(destination, "provider")+"\n" {
		t.Fatalf("manual installation failed: %v", err)
	}
	for path, mode := range map[string]os.FileMode{".": 0o700, "provider": 0o700, "olympus": 0o700, "app.pem": 0o600, "config.json": 0o600} {
		info, err := os.Stat(filepath.Join(destination, path))
		if err != nil || info.Mode().Perm() != mode || !ownedPrivate(info) {
			t.Errorf("unexpected mode or ownership for %s", path)
		}
	}
	if installManualProvider(paths, io.Discard) == nil {
		t.Error("accepted existing destination")
	}
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatal(err)
	}
	paths[2] += "-new"
	if installManualProvider(paths, io.Discard) == nil {
		t.Error("accepted public key input file")
	}
}

func TestManualSlackBindingUsesValidatedBuffers(t *testing.T) {
	root := t.TempDir()
	app, bot := filepath.Join(root, "app"), filepath.Join(root, "bot")
	write := func(path, value string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(app, "xapp-original\n", 0o600)
	write(bot, "invalid", 0o600)
	calls := 0
	deps := Deps{Runner: RunnerFunc(func(_ context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
		keys := []string{"SLACK_APP_TOKEN", "SLACK_BOT_TOKEN"}
		expected := []string{"xapp-original\n", "xoxb-original\n"}
		if calls >= len(keys) {
			t.Fatal("unexpected binding call")
		}
		if calls == 0 {
			replacement := filepath.Join(root, "replacement")
			write(replacement, "unvalidated replacement", 0o600)
			if err := os.Rename(replacement, bot); err != nil {
				t.Fatal(err)
			}
			write(app, "unvalidated replacement", 0o600)
		}
		wantArgs := []string{"secret", "set-custom", "--sandbox", "builder", "--host", "slack.com", "--header", "Authorization", "--env", keys[calls], "--value-stdin"}
		if program != "sbx" || !reflect.DeepEqual(args, wantArgs) {
			t.Fatal("unexpected binding command or arguments")
		}
		data, err := io.ReadAll(options.Stdin)
		if err != nil || string(data) != expected[calls] {
			t.Fatal("binding did not receive the validated snapshot")
		}
		calls++
		return nil, nil
	})}
	args := []string{"bind-slack", "builder", app, bot}
	const rejection = "factory: Expected private files containing the Slack app-level and bot tokens.\n"
	runCLI(t, deps, args, 1, "", rejection)
	write(bot, "xoxb-original\n", 0o600)
	if err := os.Chmod(bot, 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, deps, args, 1, "", rejection)
	if calls != 0 {
		t.Fatal("bound a credential before validating both files")
	}
	if err := os.Chmod(bot, 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, deps, args, 0, "", "")
	if calls != 2 {
		t.Fatalf("got %d binding calls", calls)
	}
}
