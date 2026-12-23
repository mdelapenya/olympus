package factory

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

type SetupInput struct {
	Organization, User, SlackWorkspace, SlackChannel string
	AllowMissingChannel                              bool
}

type Metadata map[string]json.RawMessage

func (s Service) Setup(ctx context.Context, directory string, input SetupInput) (string, error) {
	root, err := s.openTeamRoot(ctx, directory)
	if err != nil {
		return "", err
	}
	defer root.Close()

	var pin string
	err = s.WithTeamLock(ctx, root, func() error {
		config, err := ReadSettings(root)
		if errors.Is(err, os.ErrNotExist) {
			factory, err := canonicalPath(s.FactoryRoot)
			if err != nil {
				return errors.New("Could not resolve the factory checkout.")
			}
			head, err := s.setupGit(ctx, factory, "rev-parse", "HEAD")
			if err != nil {
				return err
			}
			config = Metadata{"version": json.RawMessage("1"), "upstreamCommit": jsonString(head)}
		} else if err != nil {
			return err
		}
		pin = verifyString(config, "upstreamCommit")
		var version float64
		if json.Unmarshal(config["version"], &version) != nil || version != 1 || !verifyCommit.MatchString(pin) {
			return errors.New("Set the factory upstream commit.")
		}
		owner := input.Organization
		if input.User != "" {
			if owner != "" {
				return errors.New("Choose either a GitHub organization or a personal account.")
			}
			owner = input.User
		}
		if !githubName.MatchString(owner) || !verifyWorkspace.MatchString(input.SlackWorkspace) ||
			!(input.AllowMissingChannel && input.SlackChannel == "" || verifyChannel.MatchString(input.SlackChannel)) {
			return errors.New("Configure the team GitHub owner, Slack workspace and channel with setup.")
		}
		team := metadataObject(config["team"])
		if input.User != "" {
			delete(team, "githubOrganization")
			team["githubUser"] = jsonString(input.User)
		} else {
			delete(team, "githubUser")
			team["githubOrganization"] = jsonString(input.Organization)
		}
		team["slackWorkspaceId"] = jsonString(input.SlackWorkspace)
		if input.SlackChannel == "" {
			delete(team, "slackChannelId")
		} else {
			team["slackChannelId"] = jsonString(input.SlackChannel)
		}
		config["team"], err = json.Marshal(team)
		if err != nil {
			return err
		}
		return writeSettings(root, config)
	})
	return pin, err
}

func jsonString(value string) json.RawMessage {
	data, _ := json.Marshal(value)
	return data
}

// metadataObject also preserves enumerable fields of legacy array and string team values.
func metadataObject(data json.RawMessage) Metadata {
	var object Metadata
	if json.Unmarshal(data, &object) == nil && object != nil {
		return object
	}
	object = make(Metadata)
	var list []json.RawMessage
	if json.Unmarshal(data, &list) == nil {
		for index, value := range list {
			object[fmt.Sprint(index)] = value
		}
	}
	var value string
	if json.Unmarshal(data, &value) == nil {
		for index, char := range []rune(value) {
			object[fmt.Sprint(index)] = jsonString(string(char))
		}
	}
	return object
}

func ReadSettings(root *os.File) (Metadata, error) {
	path := filepath.Join(root.Name(), "factory.json")
	invalid := fmt.Errorf("Invalid metadata file: %s", path)
	fd, err := unix.Openat(int(root.Fd()), "factory.json", readFlags, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err != nil {
		return nil, invalid
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxMetadata {
		return nil, invalid
	}
	data, err := io.ReadAll(io.LimitReader(file, maxMetadata+1))
	if err != nil || len(data) > maxMetadata {
		return nil, invalid
	}
	if !json.Valid(data) {
		return nil, errors.New("Invalid JSON in factory.json.")
	}
	return metadataObject(data), nil
}

func (s Service) setupGit(ctx context.Context, root string, args ...string) (string, error) {
	runner := s.Runner
	if runner == nil {
		runner = commandRunner{}
	}
	const failure = "git -C failed. Check ENROLLMENT.md for recovery."
	output, err := runner.Run(ctx, "git", append([]string{"-C", root}, args...), ExecOptions{Failure: failure})
	if err != nil {
		return "", errors.New(failure)
	}
	return trimProbeOutput(decodeProbeOutput(output)), nil
}

func (s Service) WithTeamLock(ctx context.Context, root *os.File, work func() error) (err error) {
	gitDir, err := s.setupGit(ctx, root.Name(), "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	const name = "factory-onboard.lock"
	locked := errors.New("Enrollment is locked. Verify its operator has stopped before clearing the lock.")
	if !filepath.IsAbs(gitDir) {
		return locked
	}
	fd, err := unix.Open(gitDir, readFlags|unix.O_DIRECTORY, 0)
	if err != nil {
		return locked
	}
	defer unix.Close(fd)
	if unix.Mkdirat(fd, name, 0o700) != nil {
		return locked
	}
	defer func() {
		if unlockErr := unix.Unlinkat(fd, name, unix.AT_REMOVEDIR); unlockErr != nil && err == nil {
			err = errors.New("Could not remove the enrollment lock.")
		}
	}()
	current, statErr := os.Stat(root.Name())
	opened, openErr := root.Stat()
	if statErr != nil || openErr != nil || !os.SameFile(current, opened) {
		return errors.New("Pass the root of the team Git checkout.")
	}
	return work()
}

func writeSettings(root *os.File, config Metadata) error {
	failure := errors.New("Could not write factory.json.")
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil || len(data)+1 > maxMetadata {
		return failure
	}
	dir := int(root.Fd())
	stage := ".factory-write-" + rand.Text()
	fd, err := unix.Openat(dir, stage, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return failure
	}
	defer unix.Unlinkat(dir, stage, 0)
	file := os.NewFile(uintptr(fd), stage)
	n, writeErr := file.Write(append(data, '\n'))
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil || n != len(data)+1 {
		return failure
	}
	if unix.Renameat(dir, stage, dir, "factory.json") != nil {
		return failure
	}
	return nil
}

func parseSetup(args []string) ([]string, SetupInput, error) {
	required := []string{"--github-org", "--slack-workspace", "--slack-channel"}
	values := make(map[string]string)
	var rest []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		option, value, inline := strings.Cut(arg, "=")
		switch option {
		case "--github-user", required[0], required[1], required[2]:
			if !inline {
				i++
				if i == len(args) {
					return nil, SetupInput{}, fmt.Errorf("Option '%s <value>' argument missing", option)
				}
				value = args[i]
				if len(value) > 1 && strings.HasPrefix(value, "-") {
					return nil, SetupInput{}, fmt.Errorf("Option '%s' argument is ambiguous.\nDid you forget to specify the option argument for '%s'?\nTo specify an option argument starting with a dash use '%s=-XYZ'.", option, option, option)
				}
			}
			values[option] = value
		default:
			if len(arg) > 1 && strings.HasPrefix(arg, "-") {
				_, err := factoryPositionals([]string{arg}, 0)
				return nil, SetupInput{}, err
			}
			rest = append(rest, arg)
		}
	}
	positionals, err := factoryPositionals(rest, 1)
	if err != nil {
		return nil, SetupInput{}, err
	}
	if _, user := values["--github-user"]; user {
		if _, org := values["--github-org"]; org {
			return nil, SetupInput{}, errors.New("Choose either --github-org or --github-user.")
		}
		required[0] = "--github-user"
	}
	var missing []string
	for _, option := range required {
		if values[option] == "" {
			missing = append(missing, option)
		}
	}
	if len(missing) > 0 {
		return nil, SetupInput{}, errors.New("Missing options " + strings.Join(missing, ", "))
	}
	return positionals, SetupInput{Organization: values["--github-org"], User: values["--github-user"], SlackWorkspace: values[required[1]], SlackChannel: values[required[2]]}, nil
}
