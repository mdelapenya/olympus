package factory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const setupTestPin = "0123456789012345678901234567890123456789"

func setupFixture(t *testing.T) (string, string, Deps, *int) {
	t.Helper()
	team, deps := fixture(t)
	gitDir := t.TempDir()
	headCalls := new(int)
	original := deps.Runner
	deps.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
		if program == "git" {
			switch {
			case reflect.DeepEqual(args, []string{"-C", deps.FactoryRoot, "rev-parse", "HEAD"}):
				*headCalls++
				return []byte(setupTestPin + "\n"), nil
			case reflect.DeepEqual(args, []string{"-C", team, "rev-parse", "--path-format=absolute", "--git-common-dir"}):
				return []byte(gitDir + "\n"), nil
			}
		}
		return original.Run(ctx, program, args, options)
	})
	return team, gitDir, deps, headCalls
}

func TestSetupPreservesPinAndExtensions(t *testing.T) {
	team, gitDir, deps, heads := setupFixture(t)
	args := []string{"setup", "--github-org", "example", team, "--slack-workspace=T123", "--slack-channel=C123"}
	want := "Wrote factory.json with upstream revision " + setupTestPin + "\n"
	runCLI(t, deps, args, 0, want, "")
	path := filepath.Join(team, "factory.json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("factory metadata mode: %v, %v", info, err)
	}
	withExtensions := `{"version":1,"Version":4,"upstreamCommit":"` + setupTestPin + `","UpstreamCommit":"extension","team":{"SlackChannelId":"extension","nested":{"number":9007199254740993}}}`
	if err := os.WriteFile(path, []byte(withExtensions), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, deps, append(args, "--slack-channel=G123"), 0, want, "")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var config Metadata
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	nested := metadataObject(config["team"])
	var extension Metadata
	_ = json.Unmarshal(nested["nested"], &extension)
	if *heads != 1 || string(config["Version"]) != "4" || verifyString(config, "UpstreamCommit") != "extension" ||
		verifyString(nested, "SlackChannelId") != "extension" || verifyString(nested, "slackChannelId") != "G123" ||
		string(extension["number"]) != "9007199254740993" {
		t.Fatalf("unexpected settings after rerun: %s", data)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "factory-onboard.lock")); !os.IsNotExist(err) {
		t.Fatalf("lock still present: %v", err)
	}
}

func TestSetupRejectsInvalidInputsAndUnsafeMetadata(t *testing.T) {
	team, gitDir, deps, _ := setupFixture(t)
	args := []string{"setup", team, "--github-org=example", "--slack-workspace=T123", "--slack-channel=C123"}
	runCLI(t, deps, append(args, "--slack-channel="), 1, "", "factory: Missing options --slack-channel\n")
	runCLI(t, deps, append(args, "--slack-channel=wrong"), 1, "", "factory: Configure the team GitHub owner, Slack workspace and channel with setup.\n")
	lock := filepath.Join(gitDir, "factory-onboard.lock")
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	runCLI(t, deps, args, 1, "", "factory: Enrollment is locked. Verify its operator has stopped before clearing the lock.\n")
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(team, "factory.json")
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), path); err != nil {
		t.Fatal(err)
	}
	runCLI(t, deps, args, 1, "", "factory: Invalid metadata file: "+path+"\n")
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("metadata symlink changed: %v, %v", info, err)
	}
}

func TestSetupGuidedChannelAndInvalidPin(t *testing.T) {
	team, _, deps, heads := setupFixture(t)
	service := Service{FactoryRoot: deps.FactoryRoot, Runner: deps.Runner}
	input := SetupInput{Organization: "example", SlackWorkspace: "T123", AllowMissingChannel: true}
	if pin, err := service.Setup(context.Background(), team, input); pin != setupTestPin || err != nil {
		t.Fatalf("guided setup: pin %q, error %v", pin, err)
	}
	path := filepath.Join(team, "factory.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	config := metadataObject(data)
	if _, exists := metadataObject(config["team"])["slackChannelId"]; exists {
		t.Fatal("guided settings should omit a missing channel")
	}
	cases := map[string]string{
		`{"version":2,"upstreamCommit":"` + setupTestPin + `"}`: "Set the factory upstream commit.",
		`{"version":1,"upstreamCommit":"invalid"}`:              "Set the factory upstream commit.",
		`{"version":`: "Invalid JSON in factory.json.",
	}
	for contents, want := range cases {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := service.Setup(context.Background(), team, input)
		if err == nil || err.Error() != want {
			t.Fatalf("settings %s: got %v, want %q", contents, err, want)
		}
		actual, err := os.ReadFile(path)
		if err != nil || string(actual) != contents || *heads != 1 {
			t.Fatalf("settings or pin changed after failure: %s, %v, %d HEAD reads", actual, err, *heads)
		}
	}
}

func TestConflictingGitHubOwners(t *testing.T) {
	if _, _, err := parseSetup([]string{"team", "--github-user=example", "--github-org=example", "--slack-workspace=T123", "--slack-channel=C123"}); err == nil {
		t.Fatal("accepted conflicting owner options")
	}
	if owner, _ := githubOwner(Metadata{"githubUser": jsonString("example"), "githubOrganization": jsonString("example")}); owner != "" {
		t.Fatal("accepted conflicting team ownership")
	}
}
