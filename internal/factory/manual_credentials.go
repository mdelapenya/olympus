package factory

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"strings"
)

func installManualProvider(paths []string, out io.Writer) error {
	failure := errors.New("Provider setup failed. Use private input files and a new private destination outside sandbox mounts.")
	if !filepath.IsAbs(paths[2]) {
		return failure
	}
	destination := filepath.Clean(paths[2])
	parent, err := canonicalPath(filepath.Dir(destination))
	if err != nil || privateAncestors(parent) != nil {
		return failure
	}
	configData, err := readManualCredential(paths[0])
	if err != nil {
		return failure
	}
	var config GitHubConfig
	if json.Unmarshal(configData, &config) != nil || validateGitHubConfig(config) != nil {
		return failure
	}
	key, err := readManualCredential(paths[1])
	if err != nil {
		return failure
	}
	if _, err := parseAppKey(key); err != nil {
		return failure
	}
	launcher, err := installProviderDirectory(filepath.Join(parent, filepath.Base(destination)), config, key, false, true, nil)
	if err != nil {
		return err
	}
	return writeOutput(out, launcher+"\n")
}

func readManualCredential(path string) ([]byte, error) {
	file, err := canonicalPath(path)
	if err != nil {
		return nil, err
	}
	return readEnrollmentFile(file, true)
}

var manualSandboxName = regexp.MustCompile("^[a-zA-Z0-9.-]+$")

func (s Service) bindManualSlack(ctx context.Context, sandbox string, paths []string) error {
	if !manualSandboxName.MatchString(sandbox) {
		return errors.New("Invalid sandbox name.")
	}
	var tokens [2][]byte
	for i, pattern := range []*regexp.Regexp{slackAppSecret, slackBotSecret} {
		token, err := readManualCredential(paths[i])
		if err != nil || !pattern.MatchString(strings.TrimSpace(string(token))) {
			return errors.New("Expected private files containing the Slack app-level and bot tokens.")
		}
		tokens[i] = token
	}
	return s.bindSlackTokens(ctx, sandbox, tokens[0], tokens[1])
}
