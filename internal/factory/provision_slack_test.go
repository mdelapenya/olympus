package factory

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProvisionSlackRetryAndReuse(t *testing.T) {
	team, workspace, deps := onboardFixture(t)
	credentials := filepath.Join(filepath.Dir(team), "credentials")
	if err := os.Mkdir(credentials, 0o700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(credentials, "config.token")
	if err := os.WriteFile(config, []byte(" \ufeff fixture-config-token\ufeff\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	metadata := filepath.Join(credentials, "builder-apps", "slack.json")
	calls := 0
	deps.HTTPClient = &http.Client{Transport: onboardTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != "https://slack.com/api/apps.manifest.create" || req.Method != "POST" ||
			req.Header.Get("Authorization") != "Bearer fixture-config-token" || req.Header.Get("Content-Type") != "application/json" {
			t.Error("unexpected Slack request")
		}
		var payload map[string]string
		var manifest struct {
			Display struct{ Name string } `json:"display_information"`
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil ||
			json.Unmarshal([]byte(payload["manifest"]), &manifest) != nil || manifest.Display.Name != "builder" {
			t.Error("request did not contain a serialized Slack manifest")
		}
		body := `{"ok":true,"app_id":"A123","credentials":"discard-me"}`
		switch calls {
		case 1:
			body = `{"ok":false,"error":"discard-me"}`
		case 2:
			// Prevent publication without creating a metadata file.
			if err := os.Mkdir(metadata, 0o700); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("saved app should prevent another Slack request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	args := []string{"provision-slack", team, "--repo=service", "builder", "--workspace", workspace, "--credentials-dir", credentials}
	runCLI(t, deps, args, 1, "", "factory: Missing options --config-token-file\n")
	runCLI(t, deps, append(args, "--apply"), 1, "", "factory: "+unknownOption("--apply").Error()+"\n")
	args = append(args, "--config-token-file", config)
	const failure = "factory: Slack app creation did not finish. Check the configuration token and workspace app list before retrying.\n"
	runCLI(t, deps, args, 1, "", failure)
	if _, err := os.Lstat(metadata); !os.IsNotExist(err) {
		t.Fatalf("definitive API rejection wrote state: %v", err)
	}
	const reconcile = "factory: Slack created app A123. Reconcile slack.pending.json with the workspace app list before retrying.\n"
	runCLI(t, deps, args, 1, "", reconcile)
	if err := os.Remove(metadata); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(metadata); !os.IsNotExist(err) {
		t.Fatalf("failed publication left metadata: %v", err)
	}
	runCLI(t, deps, args, 1, "", reconcile)
	if err := os.WriteFile(metadata, []byte("{\"appId\":\"A123\",\"workspace\":\"T123\",\"repository\":\"example/service\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	runCLI(t, deps, args, 0, "Approve Slack installation and create the Socket Mode token at https://api.slack.com/apps/A123\n", "")
	if err := os.Chmod(metadata, 0o644); err != nil {
		t.Fatal(err)
	}
	s := Service{HTTPClient: deps.HTTPClient}
	plan := EnrollmentPlan{Name: "builder", Root: team, Workspace: workspace, FactoryRoot: deps.FactoryRoot, Repository: "example/service", SlackWorkspace: "T123"}
	if _, err := s.ProvisionSlack(context.Background(), plan, credentials, ""); err == nil {
		t.Fatal("accepted publicly readable Slack state")
	}
}

func TestProvisionSlackGuidedPendingAndSuccessfulSave(t *testing.T) {
	team, workspace, deps := onboardFixture(t)
	credentials := filepath.Join(filepath.Dir(team), "credentials")
	if err := os.Mkdir(credentials, 0o700); err != nil {
		t.Fatal(err)
	}
	plan := EnrollmentPlan{Name: "builder", Root: team, Workspace: workspace, FactoryRoot: deps.FactoryRoot, Repository: "example/service", SlackWorkspace: "T123", SlackManifest: Metadata{}}
	s := Service{HTTPClient: &http.Client{Transport: onboardTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"app_id":"A123","credentials":"discard-me"}`))}, nil
	})}}
	ctx := context.Background()
	if app, err := s.ProvisionSlack(ctx, plan, credentials, ""); app != nil || err != nil {
		t.Fatalf("guided pending: %v (%v)", app, err)
	}
	config := filepath.Join(credentials, "config.token")
	if err := os.WriteFile(config, []byte("fixture-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if app, err := s.ProvisionSlack(ctx, plan, credentials, config); err != nil || app == nil || app.AppID != "A123" {
		t.Fatalf("create: %v (%v)", app, err)
	}
	metadata := filepath.Join(credentials, "builder-apps", "slack.json")
	data, err := readEnrollmentFile(metadata, true)
	if err != nil || string(data) != "{\"appId\":\"A123\",\"workspace\":\"T123\",\"repository\":\"example/service\"}\n" {
		t.Fatalf("unexpected saved state %s (%v)", data, err)
	}
	plan.SlackWorkspace = "T999"
	if _, err := s.ProvisionSlack(ctx, plan, credentials, ""); err == nil {
		t.Fatal("accepted state for another workspace")
	}
}

func TestProvisionSlackLostResponseRequiresReconciliation(t *testing.T) {
	team, workspace, deps := onboardFixture(t)
	credentials := filepath.Join(filepath.Dir(team), "credentials")
	if err := os.Mkdir(credentials, 0o700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(credentials, "config.token")
	if err := os.WriteFile(config, []byte("fixture-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(credentials, "builder-apps", "slack.pending.json")
	calls := 0
	deps.HTTPClient = &http.Client{Transport: onboardTransport(func(*http.Request) (*http.Response, error) {
		calls++
		var marker SlackRegistration
		data, err := readEnrollmentFile(pending, true)
		if err != nil || json.Unmarshal(data, &marker) != nil ||
			marker != (SlackRegistration{Workspace: "T123", Repository: "example/service"}) {
			t.Fatal("invalid pending marker before request")
		}
		return nil, errors.New("fixture response lost")
	})}
	args := []string{"provision-slack", team, "builder", "--repo=service", "--workspace", workspace,
		"--credentials-dir", credentials, "--config-token-file", config}
	const reconcile = "factory: Slack app creation did not finish. Reconcile slack.pending.json with the workspace app list before retrying.\n"
	runCLI(t, deps, args, 1, "", reconcile)
	runCLI(t, deps, args, 1, "", reconcile)
	if calls != 1 {
		t.Fatalf("made %d requests following an uncertain Slack registration", calls)
	}
}
