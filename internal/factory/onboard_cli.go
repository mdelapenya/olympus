package factory

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

func parseOnboard(args []string) ([]string, map[string]string, bool, error) {
	return parseEnrollmentOptions(args, true, false)
}

func parseEnrollmentOptions(args []string, onboard, slack bool) ([]string, map[string]string, bool, error) {
	values := map[string]string{}
	var positional []string
	var apply bool
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		option, value, inline := strings.Cut(arg, "=")
		if onboard && option == "--config-token-file" {
			return nil, nil, false, unknownOption(option)
		}
		if !onboard {
			switch option {
			case "--repo", "--workspace", "--github-app", "--credentials-dir":
			case "--config-token-file":
				if !slack {
					return nil, nil, false, unknownOption(option)
				}
			default:
				if len(arg) > 1 && strings.HasPrefix(arg, "-") {
					_, err := factoryPositionals([]string{arg}, 0)
					return nil, nil, false, err
				}
			}
		}
		switch option {
		case "--apply":
			if inline {
				return nil, nil, false, errors.New("Option '--apply' does not take an argument")
			}
			apply = true
		case "--config-token-file", "--repo", "--workspace", "--runtime", "--role", "--github-app", "--credentials-dir", "--app-id", "--installation-id", "--key", "--slack-app-token-file", "--slack-bot-token-file", "--slack-bot-user":
			if !inline {
				i++
				if i == len(args) {
					return nil, nil, false, fmt.Errorf("Option '%s <value>' argument missing", option)
				}
				value = args[i]
				if len(value) > 1 && strings.HasPrefix(value, "-") {
					return nil, nil, false, fmt.Errorf("Option '%s' argument is ambiguous.\nDid you forget to specify the option argument for '%s'?\nTo specify an option argument starting with a dash use '%s=-XYZ'.", option, option, option)
				}
			}
			values[option] = value
		default:
			if len(arg) > 1 && strings.HasPrefix(arg, "-") {
				_, err := factoryPositionals([]string{arg}, 0)
				return nil, nil, false, err
			}
			positional = append(positional, arg)
		}
	}
	if len(positional) != 2 {
		return nil, nil, false, errors.New("See factory --help for the positional arguments.")
	}
	required := []string{"--repo", "--workspace"}
	if !onboard {
		required = append(required, "--credentials-dir")
	}
	if slack {
		required = append(required, "--config-token-file")
	}
	if err := missingOnboardOptions(values, "Missing options ", required...); err != nil {
		return nil, nil, false, err
	}
	return positional, values, apply, nil
}

func missingOnboardOptions(values map[string]string, prefix string, required ...string) error {
	var missing []string
	for _, option := range required {
		if values[option] == "" {
			missing = append(missing, option)
		}
	}
	if len(missing) > 0 {
		return errors.New(prefix + strings.Join(missing, ", "))
	}
	return nil
}

func (s Service) onboard(ctx context.Context, positional []string, values map[string]string, apply bool, out io.Writer) error {
	for _, option := range []string{"--role", "--runtime"} {
		if value, set := values[option]; set && value == "" {
			return errors.New("Invalid repository, role or sandbox runtime.")
		}
	}
	if value, set := values["--github-app"]; set && value == "" {
		return errors.New("Use a short engineer handle and lowercase GitHub App slug.")
	}
	p, err := s.Plan(ctx, positional[0], positional[1], PlanInput{Repo: values["--repo"], Workspace: values["--workspace"], Runtime: values["--runtime"], Role: values["--role"], App: values["--github-app"]})
	if err != nil {
		return err
	}
	if !apply {
		result, err := enrollPlanOutput(p)
		if err != nil {
			return err
		}
		return writeOutput(out, result)
	}
	if err = missingOnboardOptions(values, "Missing apply options ", "--credentials-dir", "--slack-app-token-file", "--slack-bot-token-file", "--slack-bot-user"); err != nil {
		return err
	}
	var saved SavedGitHubCredentials
	if values["--app-id"] == "" || values["--key"] == "" {
		saved, err = GitHubCredentials(p, values["--credentials-dir"])
		if err != nil {
			return err
		}
	}
	appID, key := saved.AppID, saved.Key
	if value, set := values["--app-id"]; set {
		appID = onboardID(value)
	}
	if value, set := values["--key"]; set {
		key = value
	}
	if key == "" || !validAppID(appID) {
		return errors.New("Provision a GitHub App or supply its App ID and key.")
	}
	key, err = PrivateInput(key, p.mounts())
	if err != nil {
		return err
	}
	keyData, err := readEnrollmentFile(key, true)
	if err != nil {
		return err
	}
	var installationID int64
	if value := values["--installation-id"]; value != "" {
		installationID = onboardID(value)
	} else {
		installationID, err = s.DiscoverInstallation(ctx, appID, p.Repository, keyData)
		if err != nil {
			return err
		}
	}
	record, err := s.Enroll(ctx, p, EnrollInput{AppID: appID, InstallationID: installationID, Key: key, CredentialsDir: values["--credentials-dir"],
		SlackAppTokenFile: values["--slack-app-token-file"], SlackBotTokenFile: values["--slack-bot-token-file"], SlackBotUser: values["--slack-bot-user"]})
	if err != nil {
		return err
	}
	return writeOutput(out, "Verified GitHub and Slack in "+record.Sandbox+" and wrote team/agents.json.\n")
}

func onboardID(input string) int64 {
	input = strings.TrimSpace(input)
	if len(input) > 2 && input[0] == '0' && strings.ContainsRune("xXoObB", rune(input[1])) {
		value, err := strconv.ParseInt(input, 0, 64)
		if err == nil && validAppID(value) {
			return value
		}
		return 0
	}
	value, err := strconv.ParseFloat(input, 64)
	if err != nil || value < 1 || value > 1<<53-1 || float64(int64(value)) != value {
		return 0
	}
	return int64(value)
}
