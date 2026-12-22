package factory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

type PlanInput struct {
	Repo, Workspace, Runtime, Role, App string
	AllowMissingChannel                 bool
}

type EnrollmentPlan struct {
	Root, FactoryRoot, Name, Workspace, Repo, Repository, Runtime, Role, GitHubApp string
	Organization, SlackWorkspace, SlackChannel, GitHubRegistration, Pin            string
	SlackManifest                                                                  Metadata
	Permissions                                                                    map[string]string
}

var enrollmentApp = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,33}$`)
var enrollmentRepo = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
var enrollmentRole = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
var safeCredentialPath = regexp.MustCompile(`^/[a-zA-Z0-9_./-]+$`)

// outsideMounts checks filesystem identity because a canonical path may retain
// a case alias supplied by the caller. Check an existing ancestor for paths
// that will be created during enrollment.
func outsideMounts(path string, mounts []string) bool {
	ancestor, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	for {
		_, err := os.Lstat(ancestor)
		if err == nil {
			break
		}
		parent := filepath.Dir(ancestor)
		if !errors.Is(err, os.ErrNotExist) || parent == ancestor {
			return false
		}
		ancestor = parent
	}
	ancestor, err = canonicalPath(ancestor)
	if err != nil {
		return false
	}
	for _, mount := range mounts {
		root, err := os.Stat(mount)
		if err != nil || !root.IsDir() {
			return false
		}
		inside, err := containsDirectory(root, ancestor)
		if err != nil || inside {
			return false
		}
		// A symbolic link can start within a mount and resolve somewhere else.
		// Check its lexical ancestors too, before they can be exposed in a guest.
		lexical, err := filepath.Abs(path)
		if err != nil {
			return false
		}
		for {
			if info, err := os.Stat(lexical); err == nil && os.SameFile(info, root) {
				return false
			}
			parent := filepath.Dir(lexical)
			if parent == lexical {
				break
			}
			lexical = parent
		}
	}
	return true
}

func (s Service) Plan(ctx context.Context, directory, name string, input PlanInput) (EnrollmentPlan, error) {
	var p EnrollmentPlan
	root, err := s.openTeamRoot(ctx, directory)
	if err != nil {
		return p, err
	}
	defer root.Close()
	config, err := ReadSettings(root)
	if err != nil {
		return p, err
	}
	team := metadataObject(config["team"])
	var version float64
	p.Pin = verifyString(config, "upstreamCommit")
	if json.Unmarshal(config["version"], &version) != nil || version != 1 || !verifyCommit.MatchString(p.Pin) {
		return p, errors.New("Set the factory upstream commit.")
	}
	p.Organization, p.SlackWorkspace, p.SlackChannel = verifyString(team, "githubOrganization"), verifyString(team, "slackWorkspaceId"), verifyString(team, "slackChannelId")
	if !githubName.MatchString(p.Organization) || !verifyWorkspace.MatchString(p.SlackWorkspace) || (!verifyChannel.MatchString(p.SlackChannel) && !(input.AllowMissingChannel && team["slackChannelId"] == nil)) {
		return p, errors.New("Configure the team GitHub organization, Slack workspace and channel with setup.")
	}
	p.Root, p.Name, p.Repo, p.Role, p.Runtime, p.GitHubApp = root.Name(), name, input.Repo, input.Role, input.Runtime, input.App
	if p.Role == "" {
		p.Role = "engineer"
	}
	if p.Runtime == "" {
		p.Runtime = "codex"
	}
	if p.GitHubApp == "" {
		p.GitHubApp = strings.ToLower(p.Organization) + "-" + name
	}
	if !handle.MatchString(name) || len(name) > 40 || !enrollmentApp.MatchString(p.GitHubApp) {
		return p, errors.New("Use a short engineer handle and lowercase GitHub App slug.")
	}
	if !enrollmentRepo.MatchString(p.Repo) || !enrollmentRole.MatchString(p.Role) || (p.Runtime != "claude" && p.Runtime != "codex") {
		return p, errors.New("Invalid repository, role or sandbox runtime.")
	}
	p.FactoryRoot, err = canonicalPath(s.FactoryRoot)
	if err != nil {
		return p, err
	}
	p.Workspace, err = canonicalPath(input.Workspace)
	if err != nil {
		return p, err
	}
	if err = s.validateEnrollmentContext(ctx, p); err != nil {
		return p, err
	}
	top, err := s.setupGit(ctx, p.Workspace, "rev-parse", "--show-toplevel")
	if err == nil {
		top, err = canonicalPath(top)
	}
	if err != nil || top != p.Workspace || !outsideMounts(p.Workspace, []string{p.Root, p.FactoryRoot}) || !outsideMounts(p.Root, []string{p.Workspace}) || !outsideMounts(p.FactoryRoot, []string{p.Workspace}) {
		return p, errors.New("Use a dedicated product checkout separate from the factory and team repos.")
	}
	remote, err := s.setupGit(ctx, p.Workspace, "remote", "get-url", "origin")
	p.Repository = p.Organization + "/" + p.Repo
	matches := false
	for _, prefix := range []string{"https://github.com/", "git@github.com:", "ssh://git@github.com/"} {
		matches = matches || strings.EqualFold(strings.TrimSuffix(strings.ToLower(remote), ".git"), prefix+p.Repository)
	}
	if err != nil || !matches {
		return p, errors.New("The workspace origin must match the requested repository.")
	}
	for _, path := range p.mounts() {
		if strings.Contains(path, ":") || strings.Contains(path, "\x24{{") {
			return p, errors.New("A sandbox mount path cannot contain a colon or sandbox interpolation.")
		}
	}
	var profile struct{ Permissions map[string]string }
	if err = readEnrollmentJSON(filepath.Join(p.FactoryRoot, "github", "examples", "provider.json"), &profile); err != nil {
		return p, err
	}
	p.Permissions = profile.Permissions
	if err = readEnrollmentJSON(filepath.Join(p.FactoryRoot, "slack", "manifests", "example.json"), &p.SlackManifest); err != nil {
		return p, err
	}
	display := metadataObject(p.SlackManifest["display_information"])
	display["name"] = jsonString(name)
	p.SlackManifest["display_information"], _ = json.Marshal(display)
	p.SlackManifest["features"], _ = json.Marshal(map[string]any{"bot_user": map[string]any{"display_name": name, "always_online": false}})
	query := url.Values{"name": {p.GitHubApp}, "url": {"https://github.com/" + p.Repository}, "description": {"Repository identity for a software factory engineer."}, "public": {"false"}, "webhook_active": {"false"}}
	for grant, level := range p.Permissions {
		if grant != "metadata" {
			query.Set(grant, level)
		}
	}
	p.GitHubRegistration = "https://github.com/organizations/" + p.Organization + "/settings/apps/new?" + query.Encode()
	return p, nil
}

func (p EnrollmentPlan) mounts() []string { return []string{p.Root, p.Workspace, p.FactoryRoot} }

func contextPaths(role, name string) []string {
	return []string{"ORG.md", "ACCOUNTS.md", "CHANNELS.md", "NORMS.md", "LOOPS.md", "roles/" + role + ".md", "team/" + name + "/README.md", "team/" + name + "/soul.md"}
}

func (s Service) validateEnrollmentContext(ctx context.Context, p EnrollmentPlan) error {
	resolved, err := s.setupGit(ctx, p.FactoryRoot, "rev-parse", "--verify", p.Pin+"^{commit}")
	if err != nil {
		return errors.New("Pinned factory commit is missing from this upstream checkout. Fetch it before continuing.")
	}
	if resolved != p.Pin {
		return errors.New("Factory pin must name a commit directly.")
	}
	tree, err := s.setupGit(ctx, p.FactoryRoot, "ls-tree", "-r", "--name-only", p.Pin)
	if err != nil || len(tree) > maxMetadata {
		return errors.New("Could not read the pinned factory tree.")
	}
	source := map[string]bool{}
	for _, path := range strings.Split(tree, "\n") {
		source[path] = true
	}
	if !source["NORMS.md"] || !source["LOOPS.md"] {
		return errors.New("Pinned factory commit predates reusable norms and loops.")
	}
	for _, path := range contextPaths(p.Role, p.Name) {
		if source[path] {
			body, err := s.setupGit(ctx, p.FactoryRoot, "show", p.Pin+":"+path)
			if err != nil || len(body) > maxMetadata {
				return errors.New("Could not read pinned factory context.")
			}
		}
		_, err := readEnrollmentFile(filepath.Join(p.Root, path), false)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.New("Extension document must be a regular file inside the extension: " + path)
		}
	}
	return nil
}

func readEnrollmentFile(path string, private bool) ([]byte, error) {
	resolved, err := canonicalPath(path)
	if err != nil {
		return nil, err
	}
	if resolved != path {
		return nil, errors.New("Use a canonical regular file.")
	}
	if private {
		if err := privateAncestors(filepath.Dir(path)); err != nil {
			return nil, err
		}
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxMetadata {
		return nil, errors.New("Invalid metadata file: " + path)
	}
	if private && !ownedPrivate(info) {
		return nil, errors.New("file must be owner-only")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxMetadata+1))
	if err != nil || len(data) > maxMetadata {
		return nil, errors.New("Invalid metadata file: " + path)
	}
	return data, nil
}

func ownedPrivate(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Getuid()) && info.Mode().Perm()&0o077 == 0
}

func privateAncestors(path string) error {
	for {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || (info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0) {
			return errors.New("writable ancestor")
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
	}
}

func readEnrollmentJSON(path string, target any) error {
	data, err := readEnrollmentFile(path, false)
	if err != nil {
		return err
	}
	if json.Unmarshal(data, target) != nil {
		return errors.New("Invalid metadata file: " + path)
	}
	return nil
}

func PrivateInput(file string, mounts []string) (string, error) {
	if !outsideMounts(file, mounts) {
		return "", errors.New("Keep all private inputs outside sandbox workspaces.")
	}
	path, err := canonicalPath(file)
	if err != nil {
		return "", err
	}
	_, err = readEnrollmentFile(path, true)
	return path, err
}

func PrivateCredentialDirectory(directory string, plan EnrollmentPlan) (string, error) {
	failure := errors.New("Use an owner-only credential directory outside sandbox workspaces.")
	if !outsideMounts(directory, plan.mounts()) {
		return "", failure
	}
	path, err := canonicalPath(directory)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() || !ownedPrivate(info) {
		return "", failure
	}
	if !safeCredentialPath.MatchString(path) {
		return "", errors.New("Use a credential directory without spaces or shell metacharacters.")
	}
	if err = privateAncestors(filepath.Dir(path)); err != nil {
		return "", err
	}
	return path, nil
}

func privateEnrollmentDir(path string, p EnrollmentPlan) error {
	if !outsideMounts(path, p.mounts()) {
		return errors.New("Use a regular private state directory.")
	}
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	resolved, err := PrivateCredentialDirectory(path, p)
	if err != nil || resolved != path {
		return errors.New("Use a regular private state directory.")
	}
	return nil
}

func writeEnrollmentJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil || len(data)+1 > maxMetadata {
		return errors.New("Could not encode enrollment metadata.")
	}
	stage, err := os.CreateTemp(filepath.Dir(path), ".factory-write-")
	if err != nil {
		return err
	}
	defer os.Remove(stage.Name())
	_, err = stage.Write(append(data, '\n'))
	closeErr := stage.Close()
	if err != nil || closeErr != nil {
		return errors.New("Could not write enrollment metadata.")
	}
	return os.Rename(stage.Name(), path)
}

func WriteSandboxEnvironment(p EnrollmentPlan, directory string) (string, error) {
	credentials, err := PrivateCredentialDirectory(directory, p)
	if err != nil {
		return "", err
	}
	state := filepath.Join(credentials, p.Name+"-sandbox")
	if err = privateEnrollmentDir(state, p); err != nil {
		return "", err
	}
	path := filepath.Join(state, "sbxenv.yaml")
	if !outsideMounts(path, p.mounts()) {
		return "", errors.New("Keep all private inputs outside sandbox workspaces.")
	}
	return path, writeEnrollmentJSON(path, sandboxEnvironment(p))
}

// Keep the attempt file alongside the preview so relative paths resolve from
// the same directory. Retain it once handed to sbx, which can mount the file.
func writeSandboxAttempt(p EnrollmentPlan, preview string) (string, error) {
	data, err := json.MarshalIndent(sandboxEnvironment(p), "", "  ")
	if err != nil || len(data)+1 > maxMetadata {
		return "", errors.New("Could not encode enrollment metadata.")
	}
	file, err := os.CreateTemp(filepath.Dir(preview), "create-*.sbxenv.yaml")
	if err != nil {
		return "", err
	}
	_, err = file.Write(append(data, '\n'))
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		_ = os.Remove(file.Name())
		return "", errors.New("Could not write sandbox creation template.")
	}
	return file.Name(), nil
}

func sandboxEnvironment(p EnrollmentPlan) map[string]any {
	env := map[string]string{"FACTORY_UPSTREAM": "/workspace/factory-base", "FACTORY_ROLE": p.Role, "FACTORY_MEMBER": p.Name}
	if p.SlackChannel != "" {
		env["FACTORY_SLACK_CHANNEL"] = p.SlackChannel
	}
	return map[string]any{"schemaVersion": "1", "name": p.Name, "agent": p.Runtime, "workspace": p.Workspace,
		"additionalWorkspaces": []map[string]any{{"path": p.Root, "target": "/workspace/factory-team", "readOnly": true}, {"path": p.FactoryRoot, "target": "/workspace/factory-base", "readOnly": true}},
		"kits":                 []string{filepath.Join(p.FactoryRoot, "kits", "team-context"), filepath.Join(p.FactoryRoot, "kits", "slack-socket-mode")}, "env": env}
}

type SavedGitHubCredentials struct {
	AppID int64  `json:"appId"`
	Key   string `json:"-"`
}

func GitHubCredentials(p EnrollmentPlan, directory string) (SavedGitHubCredentials, error) {
	var result SavedGitHubCredentials
	credentials, err := PrivateCredentialDirectory(directory, p)
	if err != nil {
		return result, err
	}
	state := filepath.Join(credentials, p.Name+"-apps")
	if err = privateEnrollmentDir(state, p); err != nil {
		return result, err
	}
	metadata := filepath.Join(state, "github.json")
	key := filepath.Join(state, "github.pem")
	if !outsideMounts(metadata, p.mounts()) || !outsideMounts(key, p.mounts()) {
		return result, errors.New("Keep all private inputs outside sandbox workspaces.")
	}
	data, err := readEnrollmentFile(metadata, true)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	var saved struct {
		SavedGitHubCredentials
		Slug, Repository string
	}
	if json.Unmarshal(data, &saved) != nil || saved.Slug != p.GitHubApp || saved.Repository != p.Repository {
		return result, errors.New("Saved GitHub App belongs to a different enrollment.")
	}
	result = saved.SavedGitHubCredentials
	result.Key = key
	return result, nil
}

func enrollPlanOutput(p EnrollmentPlan) (string, error) {
	data, err := json.MarshalIndent(map[string]any{"name": p.Name, "role": p.Role, "sandbox": p.Name, "runtime": p.Runtime, "repository": p.Repository,
		"slackWorkspace": p.SlackWorkspace, "slackChannel": p.SlackChannel, "githubRegistration": p.GitHubRegistration, "slackManifest": p.SlackManifest}, "", "  ")
	return fmt.Sprintf("%s\n", data), err
}
