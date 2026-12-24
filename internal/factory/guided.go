package factory

import (
	"context"
	"errors"
	"io"
	"strings"
)

func (s Service) Provision(ctx context.Context, directory, name, envFile string, out io.Writer) error {
	file, err := canonicalPath(envFile)
	if err != nil {
		return err
	}
	data, err := readEnrollmentFile(file, true)
	if err != nil {
		return err
	}
	env := parseProvisionEnv(string(data))
	owner := env["FACTORY_GITHUB_OWNER"]
	setup := SetupInput{SlackWorkspace: env["FACTORY_SLACK_WORKSPACE"], SlackChannel: env["FACTORY_SLACK_CHANNEL"], AllowMissingChannel: true}
	input := PlanInput{Repo: env["FACTORY_REPO"], Workspace: env["FACTORY_WORKSPACE"], Runtime: env["FACTORY_RUNTIME"], Role: env["FACTORY_ROLE"], App: env["FACTORY_GITHUB_APP"], AllowMissingChannel: true}
	credentials := env["FACTORY_CREDENTIALS_DIR"]
	if input.Runtime != "codex" && input.Runtime != "claude" {
		return errors.New("Choose a coding agent in the env file: FACTORY_RUNTIME=codex or FACTORY_RUNTIME=claude.")
	}
	if !githubName.MatchString(owner) {
		return errors.New("Set FACTORY_GITHUB_OWNER to a GitHub organization or personal login.")
	}
	if input.Repo == "" || input.Workspace == "" || credentials == "" || setup.SlackWorkspace == "" {
		return errors.New("Fill in the GitHub owner, repository, checkout, credential directory, and Slack workspace in the env file.")
	}
	mounts := make([]string, 0, 3)
	for _, mount := range []string{directory, input.Workspace, s.FactoryRoot} {
		path, err := canonicalPath(mount)
		if err != nil {
			return err
		}
		mounts = append(mounts, path)
	}
	if _, err := PrivateInput(file, mounts); err != nil {
		return err
	}
	root, err := s.openTeamRoot(ctx, directory)
	if err != nil {
		return err
	}
	defer root.Close()
	snapshot, err := captureVerification(root)
	if err != nil {
		return err
	}
	runtime := verifyString(metadataObject(snapshot.inventory[name]), "runtime")
	if runtime != "" {
		if runtime != input.Runtime {
			return errors.New("The engineer is already enrolled with the " + runtime + " runtime.")
		}
		if err := s.verifyCapturedRecord(ctx, root, name, snapshot); err != nil {
			return err
		}
		input.AllowMissingChannel = false
	} else {
		personal, err := s.personalOwner(ctx, owner)
		if err != nil {
			return err
		}
		if personal {
			setup.User = owner
		} else {
			setup.Organization = owner
		}
		if _, err := s.Setup(ctx, directory, setup); err != nil {
			return err
		}
	}
	plan, err := s.Plan(ctx, directory, name, input)
	if err != nil {
		return err
	}
	if !strings.EqualFold(plan.Organization, owner) {
		return errors.New("FACTORY_GITHUB_OWNER differs from the configured team owner.")
	}
	template, err := WriteSandboxEnvironment(plan, credentials)
	if err != nil {
		return err
	}
	if err := writeOutput(out, "Sandbox template: "+template+"\n"); err != nil {
		return err
	}
	if runtime != "" {
		if err := snapshot.unchanged(root); err != nil {
			return err
		}
		if s.afterEnrollment != nil {
			r := adoptionRecord(metadataObject(snapshot.inventory[name]))
			if r.Sandbox != name || r.Repository != plan.Repository || r.Role != plan.Role || r.GitHubApp != plan.GitHubApp {
				return errors.New("The saved enrollment differs from this plan. Inspect the enrolled agent before preparation.")
			}
			if err := s.afterEnrollment(r); err != nil {
				return err
			}
		}
		return writeOutput(out, "Enrollment is complete and verified. Use factory run to attach to the sandbox.\n")
	}
	return s.finishProvision(ctx, plan, setup.SlackChannel, credentials, env, out)
}

func (s Service) finishProvision(ctx context.Context, plan EnrollmentPlan, channel, credentials string, env map[string]string, out io.Writer) error {
	github, err := s.ProvisionGitHub(ctx, plan, credentials, func(url string) error {
		return writeOutput(out, "Open this link to approve GitHub App registration: "+url+"\n")
	})
	if err != nil {
		return err
	}
	saved, err := GitHubCredentials(plan, credentials)
	if err != nil {
		return err
	}
	key, err := readEnrollmentFile(saved.Key, true)
	if err != nil {
		return err
	}
	installation, err := s.DiscoverInstallation(ctx, github.AppID, plan.Repository, key)
	if err != nil {
		var status GitHubStatusError
		if !errors.As(err, &status) || status != 404 {
			return err
		}
		if err := writeOutput(out, "Install the GitHub App on only "+plan.Repository+" at https://github.com/apps/"+github.Slug+"/installations/new\n"); err != nil {
			return err
		}
	}
	slack, err := s.ProvisionSlack(ctx, plan, credentials, env["SLACK_CONFIG_TOKEN_FILE"])
	if err != nil {
		return err
	}
	appFile, botFile := env["SLACK_APP_TOKEN_FILE"], env["SLACK_BOT_TOKEN_FILE"]
	slackReady := channel != "" && appFile != "" && botFile != ""
	switch {
	case slack == nil:
		err = writeOutput(out, "Generate a token under Your App Configuration Tokens at https://api.slack.com/apps. Save it in a mode-600 file and set SLACK_CONFIG_TOKEN_FILE.\n")
	case !slackReady:
		err = writeOutput(out, "Install the Slack App in your workspace at https://api.slack.com/apps/"+slack.AppID+"\n"+
			"Create an App-Level Token with connections:write in Basic Information. Set SLACK_APP_TOKEN_FILE and SLACK_BOT_TOKEN_FILE to private mode-600 files.\n"+
			"Invite the bot to the channel and set FACTORY_SLACK_CHANNEL to that channel ID.\n")
	}
	if err != nil {
		return err
	}
	if installation == 0 || slack == nil || !slackReady {
		return writeOutput(out, "Run the same provision command again after completing these steps.\n")
	}
	botFile, err = PrivateInput(botFile, plan.mounts())
	if err != nil {
		return err
	}
	token, err := readEnrollmentFile(botFile, true)
	if err != nil {
		return err
	}
	bot, err := s.Slack(ctx, "auth.test", trimProbeOutput(string(token)), nil)
	if err != nil {
		return err
	}
	appFile, err = PrivateInput(appFile, plan.mounts())
	if err != nil {
		return err
	}
	_, err = s.Enroll(ctx, plan, EnrollInput{AppID: github.AppID, InstallationID: installation, Key: saved.Key,
		CredentialsDir: credentials, SlackAppTokenFile: appFile, SlackBotTokenFile: botFile, SlackBotUser: verifyString(bot, "user_id")})
	if err != nil {
		return err
	}
	return writeOutput(out, "Verified GitHub and Slack in "+plan.Name+" ("+plan.Runtime+") and wrote team/agents.json. Use factory run to attach.\n")
}

// parseProvisionEnv matches Node 22's parseEnv grammar. Values are data, even
// when they contain shell syntax.
func parseProvisionEnv(data string) map[string]string {
	data = strings.ReplaceAll(data, "\r", "")
	settings := make(map[string]string)
	for data = strings.TrimLeft(data, " \n"); data != ""; data = strings.TrimLeft(data, " \n") {
		if data[0] == '#' {
			_, data, _ = strings.Cut(data, "\n")
			continue
		}
		key, rest, found := strings.Cut(data, "=")
		if !found {
			break
		}
		key = strings.Trim(key, " ")
		key = strings.TrimPrefix(key, "export ")
		if key == "" {
			_, data, _ = strings.Cut(rest, "\n")
			continue
		}
		data = strings.TrimLeft(rest, " ")
		if data != "" && strings.ContainsRune("'\x60\"", rune(data[0])) {
			quote := data[0]
			if end := strings.IndexByte(data[1:], quote); end >= 0 {
				value := data[1 : end+1]
				if quote == '"' {
					value = strings.ReplaceAll(value, `\n`, "\n")
				}
				settings[key] = value
				_, data, _ = strings.Cut(data[end+2:], "\n")
				continue
			}
			if !strings.Contains(data, "\n") {
				break
			}
		}
		line, rest, newline := strings.Cut(data, "\n")
		if newline {
			line, _, _ = strings.Cut(line, "#")
		}
		settings[key] = strings.Trim(line, " ")
		data = rest
	}
	return settings
}
