package factory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const usage = "Usage: olympus factory COMMAND\n\n  roster TEAM\n"

type Deps struct {
	FactoryRoot string
	Runner      Runner
}

func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, deps Deps) int {
	if err := run(ctx, args, stdout, deps); err != nil {
		message := strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
				return ' '
			}
			return r
		}, err.Error())
		_, _ = fmt.Fprintln(stderr, "factory: "+message)
		return 1
	}
	return 0
}

func run(ctx context.Context, args []string, stdout io.Writer, deps Deps) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		return writeOutput(stdout, usage)
	}
	if args[0] != "roster" {
		return errors.New("Unknown command. See factory --help.")
	}
	team, err := rosterTeam(args[1:])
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
	service := Service{FactoryRoot: root, Runner: deps.Runner}
	result, err := service.Roster(ctx, team)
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

func rosterTeam(args []string) (string, error) {
	var positionals []string
	afterSeparator := false
	for _, arg := range args {
		switch {
		case !afterSeparator && arg == "--":
			afterSeparator = true
		case !afterSeparator && strings.HasPrefix(arg, "--"):
			option, _, _ := strings.Cut(arg, "=")
			return "", unknownOption(option)
		case !afterSeparator && strings.HasPrefix(arg, "-") && len(arg) > 1:
			_, size := utf8.DecodeRuneInString(arg[1:])
			return "", unknownOption(arg[:1+size])
		default:
			positionals = append(positionals, arg)
		}
	}
	if len(positionals) != 1 {
		return "", errors.New("See factory --help for the positional arguments.")
	}
	return positionals[0], nil
}

func unknownOption(option string) error {
	quoted, _ := json.Marshal(option)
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
			script, scriptErr := os.Stat(filepath.Join(dir, "scripts", "factory.mjs"))
			profile, profileErr := os.Stat(filepath.Join(dir, "github", "examples", "provider.json"))
			if scriptErr == nil && profileErr == nil && script.Mode().IsRegular() && profile.Mode().IsRegular() {
				return dir, nil
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	return "", errors.New("Could not find the factory checkout. Set OLYMPUS_FACTORY_ROOT.")
}
