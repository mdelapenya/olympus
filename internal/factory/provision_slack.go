package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

type SlackRegistration struct {
	AppID      string `json:"appId"`
	Workspace  string `json:"workspace"`
	Repository string `json:"repository"`
}

var slackManifestAppID = regexp.MustCompile(`^A[A-Z0-9]+$`)

func (s Service) provisionSlackCLI(ctx context.Context, args []string, values map[string]string, out io.Writer) error {
	if app, set := values["--github-app"]; set && app == "" {
		return errors.New("Use a short engineer handle and lowercase GitHub App slug.")
	}
	plan, err := s.Plan(ctx, args[0], args[1], PlanInput{Repo: values["--repo"], Workspace: values["--workspace"], App: values["--github-app"]})
	if err != nil {
		return err
	}
	app, err := s.ProvisionSlack(ctx, plan, values["--credentials-dir"], values["--config-token-file"])
	if err != nil {
		return err
	}
	return writeOutput(out, "Approve Slack installation and create the Socket Mode token at https://api.slack.com/apps/"+app.AppID+"\n")
}

// ProvisionSlack returns nil when a guided caller has neither saved state nor a configuration token.
func (s Service) ProvisionSlack(ctx context.Context, plan EnrollmentPlan, directory, configFile string) (*SlackRegistration, error) {
	credentials, err := PrivateCredentialDirectory(directory, plan)
	if err != nil {
		return nil, err
	}
	if !githubName.MatchString(plan.Name) {
		return nil, errors.New("Use a short engineer handle and lowercase GitHub App slug.")
	}
	state := filepath.Join(credentials, plan.Name+"-apps")
	if err := privateEnrollmentDir(state, plan); err != nil {
		return nil, err
	}
	lock := filepath.Join(state, "slack.lock")
	if err := os.Mkdir(lock, 0o700); err != nil {
		return nil, errors.New("App provisioning is locked. Inspect the active operator session before clearing the lock.")
	}
	defer os.Remove(lock)

	metadata := filepath.Join(state, "slack.json")
	if !outsideMounts(metadata, plan.mounts()) {
		return nil, errors.New("Keep all private inputs outside sandbox workspaces.")
	}
	if _, err := os.Lstat(metadata); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return nil, err
		}
		data, err := readEnrollmentFile(metadata, true)
		if err != nil {
			return nil, err
		}
		var app SlackRegistration
		if json.Unmarshal(data, &app) != nil || !slackManifestAppID.MatchString(app.AppID) || app.Workspace != plan.SlackWorkspace || app.Repository != plan.Repository {
			return nil, errors.New("Slack enrollment does not match the saved app.")
		}
		return &app, nil
	}
	pending := filepath.Join(state, "slack.pending.json")
	if !outsideMounts(pending, plan.mounts()) {
		return nil, errors.New("Keep all private inputs outside sandbox workspaces.")
	}
	if _, err := os.Lstat(pending); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return nil, err
		}
		var prior SlackRegistration
		data, err := readEnrollmentFile(pending, true)
		if err != nil {
			return nil, err
		}
		if json.Unmarshal(data, &prior) == nil && slackManifestAppID.MatchString(prior.AppID) {
			return nil, slackReconciliationError(prior.AppID)
		}
		return nil, slackReconciliationError("")
	}
	if configFile == "" {
		return nil, nil
	}
	tokenFile, err := PrivateInput(configFile, plan.mounts())
	if err != nil {
		return nil, err
	}
	token, err := readEnrollmentFile(tokenFile, true)
	if err != nil {
		return nil, err
	}
	manifest, err := json.Marshal(plan.SlackManifest)
	if err != nil {
		return nil, errors.New("Could not encode the Slack app manifest.")
	}
	payload, _ := json.Marshal(map[string]string{"manifest": string(manifest)})
	var reply struct {
		OK    *bool  `json:"ok"`
		AppID string `json:"app_id"`
	}
	const failure = "Slack app creation did not finish. Check the configuration token and workspace app list before retrying."
	app := SlackRegistration{Workspace: plan.SlackWorkspace, Repository: plan.Repository}
	marker, _ := json.Marshal(app)
	if err := storeAppState(pending, append(marker, '\n')); err != nil {
		return nil, errors.New("Could not save pending Slack registration.")
	}
	_, err = s.enrollmentRequestWithTimeout(ctx, http.MethodPost, "https://slack.com/api/apps.manifest.create", trimProbeOutput(string(token)), "application/json", bytes.NewReader(payload), &reply, 15*time.Second)
	if err == nil && reply.OK != nil && !*reply.OK && reply.AppID == "" {
		if err := os.Remove(pending); err != nil {
			return nil, slackReconciliationError("")
		}
		return nil, errors.New(failure)
	}
	if err != nil || reply.OK == nil || !*reply.OK || !slackManifestAppID.MatchString(reply.AppID) {
		return nil, slackReconciliationError("")
	}
	app.AppID = reply.AppID
	encoded, _ := json.Marshal(app)
	if err := storeAppState(metadata, append(encoded, '\n')); err != nil {
		_ = writeEnrollmentJSON(pending, app)
		return nil, slackReconciliationError(app.AppID)
	}
	_ = os.Remove(pending)
	return &app, nil
}

func slackReconciliationError(appID string) error {
	if appID != "" {
		return fmt.Errorf("Slack created app %s. Reconcile slack.pending.json with the workspace app list before retrying.", appID)
	}
	return errors.New("Slack app creation did not finish. Reconcile slack.pending.json with the workspace app list before retrying.")
}
