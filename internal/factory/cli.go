package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const usage = "Usage: olympus factory COMMAND\n\n  doctor\n  manifest github APP-SLUG HTTPS-HOMEPAGE\n  manifest slack BOT-NAME\n  roster TEAM\n  verify TEAM NAME\n  run TEAM NAME\n  setup TEAM (--github-org ORG | --github-user LOGIN) --slack-workspace T... --slack-channel C...\n  onboard TEAM NAME --repo REPO --workspace CHECKOUT [--role ROLE] [--runtime codex|claude] [--github-app SLUG]\n  onboard TEAM NAME ... --apply --credentials-dir DIR [--app-id ID --installation-id ID --key FILE]\n    --slack-app-token-file FILE --slack-bot-token-file FILE --slack-bot-user U...\n  provision-github TEAM NAME --repo REPO --workspace CHECKOUT --credentials-dir DIR [--github-app SLUG]\n  provision-slack TEAM NAME --repo REPO --workspace CHECKOUT --credentials-dir DIR --config-token-file FILE [--github-app SLUG]\n  provision TEAM NAME --env-file FILE\n  install-github-provider CONFIG KEY DESTINATION\n  bind-slack SANDBOX APP_TOKEN_FILE BOT_TOKEN_FILE\n  sandbox-template TEAM NAME --repo REPO --workspace CHECKOUT --credentials-dir DIR [--runtime codex|claude] [--github-app SLUG]\n"

type Deps struct {
	afterEnrollment       func(EnrollmentRecord) error
	AttachContext         context.Context
	FactoryRoot           string
	Runner                Runner
	HTTPClient            *http.Client
	Clock                 func() time.Time
	GitHubListen          func(context.Context, string, string) (net.Listener, error)
	GitHubApprovalTimeout time.Duration
}

func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, deps Deps) int {
	if len(args) > 0 && args[0] == "manifest" {
		return RunManifest(args[1:], stdout, stderr)
	}
	if err := run(ctx, args, stdin, stdout, stderr, deps); err != nil {
		message := strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
				return ' '
			}
			return r
		}, err.Error())
		_, _ = fmt.Fprintln(stderr, "factory: "+message)
		return 1
	}
	return 0
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, deps Deps) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		return writeOutput(stdout, usage)
	}
	if args[0] == "doctor" {
		return doctor(ctx, args[1:], stdout, deps.Runner)
	}
	switch args[0] {
	case "install-github-provider":
		paths, err := factoryPositionals(args[1:], 3)
		if err != nil {
			return err
		}
		return installManualProvider(paths, stdout)
	case "bind-slack":
		paths, err := factoryPositionals(args[1:], 3)
		if err != nil {
			return err
		}
		return (Service{Runner: deps.Runner}).bindManualSlack(ctx, paths[0], paths[1:])
	}
	if args[0] != "sandbox-template" && args[0] != "roster" && args[0] != "verify" && args[0] != "run" && args[0] != "setup" && args[0] != "onboard" && args[0] != "provision-github" && args[0] != "provision-slack" && args[0] != "provision" {
		return errors.New("Unknown command. See factory --help.")
	}
	count := 1
	if args[0] == "verify" || args[0] == "run" {
		count = 2
	}
	var positionals []string
	var setupInput SetupInput
	var onboardValues map[string]string
	var apply bool
	var err error
	if args[0] == "onboard" {
		positionals, onboardValues, apply, err = parseOnboard(args[1:])
	} else if args[0] == "sandbox-template" {
		required := []string{"--repo", "--workspace", "--credentials-dir"}
		options := []string{"--repo", "--workspace", "--credentials-dir", "--role", "--runtime", "--github-app"}
		positionals, onboardValues, _, err = parseFactoryOptions(args[1:], options, false, required)
	} else if args[0] == "provision-github" || args[0] == "provision-slack" {
		positionals, onboardValues, _, err = parseEnrollmentOptions(args[1:], false, args[0] == "provision-slack")
	} else if args[0] == "provision" {
		options := []string{"--env-file"}
		positionals, onboardValues, _, err = parseFactoryOptions(args[1:], options, false, options)
	} else if args[0] == "setup" {
		positionals, setupInput, err = parseSetup(args[1:])
	} else {
		positionals, err = factoryPositionals(args[1:], count)
	}
	if err != nil {
		return err
	}
	root := deps.FactoryRoot
	if root == "" {
		root, err = discoverFactoryRoot()
		if err != nil {
			return err
		}
	}
	service := Service{afterEnrollment: deps.afterEnrollment, FactoryRoot: root, Runner: deps.Runner, HTTPClient: deps.HTTPClient, Clock: deps.Clock, GitHubListen: deps.GitHubListen, GitHubApprovalTimeout: deps.GitHubApprovalTimeout}
	if args[0] == "sandbox-template" {
		values := onboardValues
		plan, err := service.Plan(ctx, positionals[0], positionals[1], PlanInput{Repo: values["--repo"], Workspace: values["--workspace"], Runtime: values["--runtime"], Role: values["--role"], App: values["--github-app"]})
		if err != nil {
			return err
		}
		path, err := WriteSandboxEnvironment(plan, values["--credentials-dir"])
		if err != nil {
			return err
		}
		return writeOutput(stdout, path+"\n")
	}
	if args[0] == "provision" {
		return service.Provision(ctx, positionals[0], positionals[1], onboardValues["--env-file"], stdout)
	}
	if args[0] == "onboard" {
		return service.onboard(ctx, positionals, onboardValues, apply, stdout)
	}
	if args[0] == "provision-slack" {
		return service.provisionSlackCLI(ctx, positionals, onboardValues, stdout)
	}
	if args[0] == "provision-github" {
		return service.provisionGitHubCLI(ctx, positionals, onboardValues, stdout)
	}
	if args[0] == "setup" {
		pin, err := service.Setup(ctx, positionals[0], setupInput)
		if err != nil {
			return err
		}
		return writeOutput(stdout, "Wrote factory.json with upstream revision "+pin+"\n")
	}
	if args[0] == "run" {
		attachContext := deps.AttachContext
		if attachContext == nil {
			attachContext = ctx
		}
		return service.Launch(ctx, attachContext, positionals[0], positionals[1], stdin, stdout, stderr)
	}
	if args[0] == "verify" {
		if err := service.Verify(ctx, positionals[0], positionals[1]); err != nil {
			return err
		}
		return writeOutput(stdout, "Verified GitHub and Slack in "+positionals[1]+".\n")
	}
	result, err := service.Roster(ctx, positionals[0])
	if err != nil {
		return err
	}
	return writeOutput(stdout, result+"\n")
}

func writeOutput(out io.Writer, value string) error {
	if n, err := io.WriteString(out, value); err != nil || n != len(value) {
		return errors.New("Could not write command output.")
	}
	return nil
}

func factoryPositionals(args []string, count int) ([]string, error) {
	var positionals []string
	afterSeparator := false
	for _, arg := range args {
		switch {
		case !afterSeparator && arg == "--":
			afterSeparator = true
		case !afterSeparator && strings.HasPrefix(arg, "--"):
			option, _, _ := strings.Cut(arg, "=")
			if option == "--" {
				option = arg
			}
			return nil, unknownOption(option)
		case !afterSeparator && strings.HasPrefix(arg, "-") && len(arg) > 1:
			r, size := utf8.DecodeRuneInString(arg[1:])
			if r > 0xFFFF {
				lead, _ := utf16.EncodeRune(r)
				return nil, unknownOptionDiagnostic("-�", fmt.Sprintf(`"-\u%04x"`, lead))
			}
			return nil, unknownOption(arg[:1+size])
		default:
			positionals = append(positionals, arg)
		}
	}
	if len(positionals) != count {
		return nil, errors.New("See factory --help for the positional arguments.")
	}
	return positionals, nil
}

func unknownOption(option string) error {
	var quoted bytes.Buffer
	encoder := json.NewEncoder(&quoted)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(option)
	return unknownOptionDiagnostic(option, nodeQuotedOption.Replace(strings.TrimSuffix(quoted.String(), "\n")))
}

func unknownOptionDiagnostic(option, quoted string) error {
	return fmt.Errorf("Unknown option '%s'. To specify a positional argument starting with a '-', place it at the end of the command after '--', as in '-- %s", option, quoted)
}

func discoverFactoryRoot() (string, error) {
	if root := os.Getenv("OLYMPUS_FACTORY_ROOT"); root != "" {
		return root, nil
	}
	executable, _ := os.Executable()
	executable, _ = filepath.EvalSymlinks(executable)
	working, _ := os.Getwd()
	if executable != "" {
		executable = filepath.Dir(executable)
	}
	for _, start := range []string{executable, working} {
		for dir := start; dir != ""; dir = filepath.Dir(dir) {
			source, sourceErr := os.Stat(filepath.Join(dir, "cmd", "olympus", "main.go"))
			profile, profileErr := os.Stat(filepath.Join(dir, "github", "examples", "provider.json"))
			if sourceErr == nil && profileErr == nil && source.Mode().IsRegular() && profile.Mode().IsRegular() {
				return dir, nil
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	return "", errors.New("Could not find the factory checkout. Set OLYMPUS_FACTORY_ROOT.")
}

// Node JSON.stringify leaves Unicode separators literal and still escapes backslashes.
var nodeQuotedOption = strings.NewReplacer("\\\\", "\\\\", "\\u2028", "\u2028", "\\u2029", "\u2029")
