package factory

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"unicode"
)

const canonicalUsage = `Usage: olympus COMMAND

  doctor
  init TEAM (--github-org ORG | --github-user LOGIN) --slack-workspace T... --slack-channel C...
  agent enroll NAME --team DIR [options]
    --sandbox NAME [--sandbox-id ID] | --host --workspace PATH [--github-app SLUG]
    --runtime codex|claude --role ROLE --mapping FILE --apply
    New sandbox: --repo REPO --workspace CHECKOUT [enrollment options]
  agent list --team DIR [--format human|tsv]
  agent prepare NAME --team DIR
  agent verify NAME --team DIR [--ready]
  agent run NAME --team DIR
  agent inspect [NAME] --team DIR [--mapping FILE [--sample]]
  agent status [NAME] --team DIR [--mapping FILE [--sample]]
  agent discover --team DIR [--mapping FILE] [--format human|json]
  agent provision NAME --team DIR --env-file FILE
  agent provision github|slack|env NAME --team DIR [options]
  sandbox bind-slack SANDBOX APP_TOKEN_FILE BOT_TOKEN_FILE
  github install-provider CONFIG KEY DESTINATION
  serve --team DIR [--mapping FILE] [--probe-dir DIR] [--login]
  manifest github APP-SLUG HTTPS-HOMEPAGE
  manifest slack BOT-NAME
  team context|watch
  daemon /absolute/private/directory
  lan verify|install|status|endpoints|remove /absolute/private/directory
  ping [--dry-run] HANDLE MESSAGE
  slack post|listen
  observatory serve|demo|export|probe

Enrollment previews by default; --apply changes inventory. Sandbox adoption
requires --sandbox-id ID from the preview when applying. Team commands may
use cwd only when cwd itself is a validated team root. Flags may surround
NAME; use -- to end option parsing.
`

// RunCanonical handles the public command vocabulary while preserving the legacy dispatcher.
func RunCanonical(ctx context.Context, args []string, stdin io.Reader, out, errout io.Writer, deps Deps) int {
	fail := func(err error) int {
		fmt.Fprintln(errout, "olympus: "+canonicalText(err.Error()))
		return 1
	}
	if len(args) == 0 || args[0] == "help" || (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprint(out, canonicalUsage)
		return 0
	}
	if len(args) == 1 && (args[0] == "agent" || args[0] == "sandbox" || args[0] == "github") || canonicalHelp(args) {
		fmt.Fprint(out, canonicalUsage)
		return 0
	}
	if args[0] == "doctor" {
		return Run(ctx, args, stdin, out, errout, deps)
	}
	if len(args) > 1 && args[0] == "sandbox" && args[1] == "bind-slack" {
		return Run(ctx, append([]string{"bind-slack"}, args[2:]...), stdin, out, errout, deps)
	}
	if len(args) > 1 && args[0] == "github" && args[1] == "install-provider" {
		return Run(ctx, append([]string{"install-github-provider"}, args[2:]...), stdin, out, errout, deps)
	}
	if args[0] == "init" {
		positionals, values, e := canonicalOptions(args[1:], "--github-org --github-user --slack-workspace --slack-channel", nil)
		if e != nil {
			return fail(e)
		}
		if len(positionals) != 1 {
			return fail(fmt.Errorf("Specify init TEAM and the setup options; see olympus --help."))
		}
		return Run(ctx, canonicalForward("setup", positionals, values), stdin, out, errout, deps)
	}
	if args[0] != "agent" || len(args) < 2 {
		return fail(fmt.Errorf("Unknown command; see olympus --help."))
	}
	command := args[1]
	rest := args[2:]
	legacy := map[string]string{"enroll": "onboard", "list": "roster", "verify": "verify", "run": "run", "provision": "provision"}
	if command == "provision" && len(rest) > 0 {
		switch rest[0] {
		case "github":
			legacy[command] = "provision-github"
			rest = rest[1:]
		case "slack":
			legacy[command] = "provision-slack"
			rest = rest[1:]
		case "env":
			legacy[command] = "sandbox-template"
			rest = rest[1:]
		}
	}
	allowed := map[string]string{
		"enroll": "--sandbox --sandbox-id --host --workspace --runtime --role --mapping --apply --repo --github-app --credentials-dir --app-id --installation-id --key --slack-app-token-file --slack-bot-token-file --slack-bot-user",
		"list":   "--format", "verify": "--ready", "prepare": "", "run": "", "inspect": "--mapping --sample", "status": "--mapping --sample", "discover": "--mapping --format",
		"provision": "--env-file",
	}
	switch legacy[command] {
	case "provision-github":
		allowed[command] = "--repo --workspace --github-app --credentials-dir"
	case "provision-slack":
		allowed[command] = "--repo --workspace --github-app --credentials-dir --config-token-file"
	case "sandbox-template":
		allowed[command] = "--repo --workspace --github-app --credentials-dir --runtime --role"
	}
	options, known := allowed[command]
	if !known {
		return fail(fmt.Errorf("Unknown agent command %q; see olympus --help.", command))
	}
	positional, values, parseErr := canonicalOptions(rest, "--team "+options, map[string]bool{"--apply": true, "--host": true, "--ready": true, "--sample": true})
	if parseErr != nil {
		return fail(parseErr)
	}
	teamOnly := command == "list" || command == "discover"
	optionalName := command == "status" || command == "inspect"
	if len(positional) > 1 || len(positional) == 1 && (teamOnly || positional[0] == "") || len(positional) == 0 && !teamOnly && !optionalName {
		return fail(fmt.Errorf("Check command operands and --team DIR."))
	}
	name := ""
	if len(positional) > 0 {
		name = positional[0]
	}
	if format := values["--format"]; format != "" && format != "human" && (command == "list" && format != "tsv" || command == "discover" && format != "json") {
		if command == "list" {
			return fail(fmt.Errorf("Use --format human or tsv."))
		}
		return fail(fmt.Errorf("Use --format human or json."))
	}
	root := deps.FactoryRoot
	if root == "" {
		var e error
		root, e = discoverFactoryRoot()
		if e != nil {
			return fail(e)
		}
	}
	team := values["--team"]
	delete(values, "--team")
	if team == "" {
		team = "."
		root, e := (Service{FactoryRoot: root, Runner: deps.Runner}).TeamRoot(ctx, team)
		if e != nil {
			return fail(fmt.Errorf("Specify --team DIR: %v", e))
		}
		cwd, e := os.Getwd()
		if e != nil || root != cwd {
			return fail(fmt.Errorf("Specify --team DIR; current directory is not the team root."))
		}
	}
	service := Service{FactoryRoot: root, Runner: deps.Runner, HTTPClient: deps.HTTPClient, Clock: deps.Clock, GitHubListen: deps.GitHubListen, GitHubApprovalTimeout: deps.GitHubApprovalTimeout}
	format := values["--format"]
	delete(values, "--format")
	if command == "prepare" || command == "verify" && values["--ready"] != "" {
		if err := service.prepare(ctx, team, name, command == "prepare", out, nil); err != nil {
			return fail(err)
		}
		return 0
	}
	if command == "discover" || command == "inspect" || command == "status" {
		var result any
		var e error
		switch command {
		case "discover":
			if format != "" && format != "human" && format != "json" {
				return fail(fmt.Errorf("Use --format human or json."))
			}
			mapping := values["--mapping"]
			delete(values, "--mapping")
			result, e = service.Discover(ctx, team, mapping)
		case "inspect", "status":
			mapping, sample := values["--mapping"], values["--sample"] != ""
			if sample && mapping == "" {
				return fail(fmt.Errorf("--sample requires --mapping FILE."))
			}
			delete(values, "--mapping")
			delete(values, "--sample")
			result, e = service.agentStatus(ctx, team, name, mapping, sample)
		}
		if len(values) > 0 {
			return fail(fmt.Errorf("Unknown option."))
		}
		if e != nil {
			return fail(e)
		}
		if command == "discover" && format != "json" {
			report := result.(DiscoveryReport)
			fmt.Fprintln(out, "NAME  RUNTIME  TARGET  SANDBOX  ID  STATUS  ACTION")
			for _, row := range report.Rows {
				fmt.Fprintf(out, "%s  %s  %s  %s  %s  %s  %s\n", row.Name, row.Runtime, row.TargetKind, row.Sandbox, row.SandboxID, row.Status, row.Action)
				for _, issue := range row.Issues {
					fmt.Fprintf(out, "  %s\n", canonicalText(issue))
				}
			}
			for _, issue := range report.Issues {
				fmt.Fprintf(out, "%s\n", canonicalText(issue))
			}
			return 0
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if e = enc.Encode(result); e != nil {
			return fail(e)
		}
		return 0
	}
	_, sandboxMode := values["--sandbox"]
	_, hostMode := values["--host"]
	if command == "enroll" && (sandboxMode || hostMode) {
		if sandboxMode && (hostMode || values["--sandbox"] == "") {
			return fail(fmt.Errorf("Choose --host or a nonempty --sandbox NAME."))
		}
		input := AdoptInput{Sandbox: values["--sandbox"], SandboxID: values["--sandbox-id"], Workspace: values["--workspace"], Runtime: values["--runtime"], Role: values["--role"], Mapping: values["--mapping"], Host: values["--host"] != ""}
		if app, set := values["--github-app"]; set && input.Host {
			if app == "" {
				return fail(fmt.Errorf("Supply a GitHub App slug."))
			}
			input.GitHubApp = app
			delete(values, "--github-app")
		}
		apply := values["--apply"] != ""
		for _, k := range []string{"--sandbox", "--sandbox-id", "--workspace", "--runtime", "--role", "--mapping", "--host", "--apply"} {
			delete(values, k)
		}
		if len(values) > 0 {
			return fail(fmt.Errorf("Unknown option."))
		}
		if input.Host && input.Sandbox != "" {
			return fail(fmt.Errorf("Choose --host or --sandbox."))
		}
		if apply && input.Sandbox != "" && input.SandboxID == "" {
			return fail(fmt.Errorf("Supply --sandbox-id ID from the preview."))
		}
		plan, e := service.PlanAdoption(ctx, team, name, input)
		if e != nil {
			return fail(e)
		}
		if apply {
			result, e := service.ApplyAdoption(ctx, plan)
			if e != nil {
				return fail(e)
			}
			if e = json.NewEncoder(out).Encode(result); e != nil {
				return fail(e)
			}
		} else {
			if e = json.NewEncoder(out).Encode(plan); e != nil {
				return fail(e)
			}
			if input.Sandbox != "" {
				quote := func(s string) string { return "\x27" + strings.ReplaceAll(s, "\x27", "\x27\x22\x27\x22\x27") + "\x27" }
				fmt.Fprintf(out, "Apply: olympus agent enroll %s --team %s --sandbox %s --sandbox-id %s", quote(name), quote(plan.Root), quote(input.Sandbox), quote(plan.Record.SandboxID))
				for _, option := range []struct{ key, value string }{{"--workspace", input.Workspace}, {"--runtime", input.Runtime}, {"--role", input.Role}, {"--mapping", input.Mapping}} {
					if option.value != "" {
						fmt.Fprintf(out, " %s %s", option.key, quote(option.value))
					}
				}
				fmt.Fprintln(out, " --apply")
			}
		}
		return 0
	}
	old, ok := legacy[command]
	if !ok {
		return fail(fmt.Errorf("Unknown agent command."))
	}
	if command == "list" && format != "" && format != "human" && format != "tsv" {
		return fail(fmt.Errorf("Use --format human or tsv."))
	}
	if command != "list" && format != "" {
		return fail(fmt.Errorf("Unexpected --format."))
	}
	if command == "list" && format != "tsv" {
		if len(values) != 0 {
			return fail(fmt.Errorf("Unknown option."))
		}
		roster, e := service.roster(ctx, team, true)
		if e != nil {
			return fail(e)
		}
		fmt.Fprintln(out, "MEMBER  GITHUB APP")
		rows := strings.Split(roster, "\n")
		for _, row := range rows[1:] {
			if row != "" {
				fmt.Fprintln(out, strings.Replace(row, "\t", "  ", 1))
			}
		}
		return 0
	}
	if command == "enroll" {
		for _, k := range []string{"--sandbox-id", "--mapping"} {
			if _, ok := values[k]; ok {
				return fail(fmt.Errorf("%s requires --sandbox NAME; use --host --workspace PATH for a host checkout.", k))
			}
		}
	}
	operands := []string{team}
	if name != "" {
		operands = append(operands, name)
	}
	// Fresh provisioning finishes with the same idempotent setup used for
	// repairs. Adoption above is deliberately inventory-only.
	if old == "provision" || old == "onboard" && values["--apply"] != "" {
		deps.afterEnrollment = func(record EnrollmentRecord) error {
			if err := service.prepare(ctx, team, name, true, out, &record); err != nil {
				return fmt.Errorf("Enrollment is saved. Retry with olympus agent prepare %s --team DIR. %w", name, err)
			}
			return nil
		}
	}
	return Run(ctx, canonicalForward(old, operands, values), stdin, out, errout, deps)
}

// Parse canonical flags before performing any filesystem or runner operations.
func canonicalOptions(args []string, allowed string, bools map[string]bool) ([]string, map[string]string, error) {
	options := map[string]bool{}
	for _, k := range strings.Fields(allowed) {
		options[k] = true
	}
	values := map[string]string{}
	var operands []string
	after := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !after && a == "--" {
			after = true
			continue
		}
		if !after && strings.HasPrefix(a, "-") && a != "-" {
			key, val, inline := strings.Cut(a, "=")
			if !options[key] {
				return nil, nil, fmt.Errorf("Unknown option %s; see olympus --help. Use -- before operands starting with '-'.", key)
			}
			if _, seen := values[key]; seen {
				return nil, nil, fmt.Errorf("Repeated option %s; specify it once.", key)
			}
			if bools[key] {
				if inline {
					return nil, nil, fmt.Errorf("Option %s takes no value.", key)
				}
				values[key] = "true"
				continue
			}
			if !inline {
				i++
				if i >= len(args) || strings.HasPrefix(args[i], "-") {
					return nil, nil, fmt.Errorf("Option %s requires a value; use %s=VALUE for a value starting with '-'.", key, key)
				}
				val = args[i]
			}
			if val == "" {
				return nil, nil, fmt.Errorf("Option %s requires a nonempty value.", key)
			}
			values[key] = val
		} else {
			operands = append(operands, a)
		}
	}
	return operands, values, nil
}

func canonicalForward(command string, operands []string, values map[string]string) []string {
	args := []string{command}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k == "--apply" || k == "--host" {
			args = append(args, k)
		} else {
			args = append(args, k+"="+values[k])
		}
	}
	args = append(args, "--")
	return append(args, operands...)
}

// CanonicalTeamRoot validates the selected checkout without executing tracked commands.
func CanonicalTeamRoot(ctx context.Context, directory string, deps Deps) (string, error) {
	root := deps.FactoryRoot
	var err error
	if root == "" {
		root, err = discoverFactoryRoot()
		if err != nil {
			return "", err
		}
	}
	return (Service{FactoryRoot: root, Runner: deps.Runner}).TeamRoot(ctx, directory)
}

func canonicalHelp(args []string) bool {
	for _, a := range args[1:] {
		if a == "--" {
			return false
		}
		if a == "--help" || a == "-h" {
			return true
		}
	}
	return false
}

func canonicalText(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, value)
}
