package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/teamwatch"
)

func hostCLI(t *testing.T, h *adoptionHarness, code int, args ...string) string {
	t.Helper()
	var out, stderr bytes.Buffer
	command := append([]string{"agent", args[0], "--team", h.team}, args[1:]...)
	if got := RunCanonical(t.Context(), command, nil, &out, &stderr, Deps{FactoryRoot: h.service.FactoryRoot, Runner: h.service.Runner}); got != code {
		t.Fatalf("%v exit %d: %s %s", args, got, &out, &stderr)
	}
	return out.String()
}

func hostFixture(t *testing.T, inventory string) *adoptionHarness {
	t.Helper()
	h := adoptionFixture(t)
	h.host = filepath.Join(filepath.Dir(h.team), "product")
	if err := os.Mkdir(h.host, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.team, "team", "agents.json"), []byte(inventory), 0600); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestHostRosterAndWatcher(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		inventory := "{}"
		want := "member\tapp\n"
		if mixed {
			inventory = `{"builder":{"sandbox":"worker-c","githubApp":"builder-app"}}`
			want += "builder\tbuilder-app\n"
		}
		h := hostFixture(t, inventory)
		enroll := []string{"enroll", "observer", "--host", "--workspace", h.host, "--apply"}
		hostCLI(t, h, 0, enroll...)
		if got := hostCLI(t, h, 0, "list"); !strings.Contains(got, "observer  (unconfigured)\n") {
			t.Fatal(got)
		}
		tsv := hostCLI(t, h, 0, "list", "--format", "tsv")
		if tsv != want {
			t.Fatalf("unexpected roster %q", tsv)
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "watch.tsv")
		if err := os.WriteFile(path, []byte(tsv), 0600); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{"PR_WATCH_ROSTER": path, "PR_WATCH_REPOS": "example/product", "XDG_STATE_HOME": dir}
		deps := teamwatch.Dependencies{Env: func(k string) string { return env[k] }, RunProcess: func(context.Context, string, []string, string, []string) (string, int) { return "", 0 }}
		var output bytes.Buffer
		expected := 2 // A header alone has no watchable members.
		if mixed {
			expected = 0
		}
		if code := teamwatch.Run(t.Context(), []string{"scan", "builder"}, &output, &output, deps); code != expected {
			t.Fatalf("watch exit %d: %s", code, &output)
		}
		for _, bad := range []string{"", "Not/slug", "bad\nslug", "-bad"} {
			hostCLI(t, h, 1, append(enroll, "--github-app="+bad)...)
		}
		hostCLI(t, h, 0, append(enroll, "--github-app", "observer-app")...)
		hostCLI(t, h, 0, enroll...)
		hostCLI(t, h, 1, append(enroll, "--github-app", "other-app")...)
		if got := hostCLI(t, h, 0, "list", "--format=tsv"); got != want+"observer\tobserver-app\n" {
			t.Fatal(got)
		}
	}
}

func TestHostInvalidAppMetadata(t *testing.T) {
	for _, app := range []string{`null`, `42`, `true`, `["valid"]`, `"bad/slug"`} {
		h := hostFixture(t, `{"observer":{"host":"/checkout","githubApp":`+app+`}}`)
		for _, format := range []string{"tsv", "human"} {
			hostCLI(t, h, 1, "list", "--format", format)
		}
	}
}

func TestHostObservationEvidence(t *testing.T) {
	h := hostFixture(t, "{}")
	hostCLI(t, h, 0, "enroll", "observer", "--host", "--workspace", h.host, "--apply")
	path := filepath.Join(filepath.Dir(h.team), "mapping.json")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(auth, health string, flags ...string) {
		t.Helper()
		for _, args := range [][]string{{"status"}, {"inspect"}, {"status", "observer"}, {"inspect", "observer"}} {
			var r AgentInspection
			if err := json.Unmarshal([]byte(hostCLI(t, h, 0, append(args, flags...)...)), &r); err != nil {
				t.Fatal(err)
			}
			if len(args) == 1 {
				r = r.Agents[0]
			}
			if r.Verified || r.Status != "unavailable" || r.Capabilities == nil || *r.Capabilities != (HostCapabilities{true, auth, health, "unsupported"}) {
				t.Fatalf("%v %+v %+v", args, r, r.Capabilities)
			}
		}
	}
	check("unauthorized", "not_sampled")
	hostCLI(t, h, 1, "status", "--sample")
	write(`{"observer":{"limit":1}}`)
	check("unauthorized", "not_sampled", "--mapping", path, "--sample")
	write(`{"observer":{"host":"/other"}}`)
	check("conflict", "not_sampled", "--mapping", path, "--sample")
	write(fmt.Sprintf(`{"observer":{"host":%q}}`, h.host))
	check("authorized", "not_sampled", "--mapping", path)
	check("authorized", "probe_failed", "--mapping", path, "--sample")
	if out, err := exec.Command("git", "init", "-q", h.host).CombinedOutput(); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	check("authorized", "healthy", "--mapping", path, "--sample")
	if err := os.Rename(h.host, h.host+".old"); err != nil {
		t.Fatal(err)
	}
	check("authorized", "missing", "--mapping", path)
	if err := os.Symlink(h.host+".old", h.host); err != nil {
		t.Fatal(err)
	}
	check("authorized", "unavailable", "--mapping", path, "--sample")
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	hostCLI(t, h, 1, "status", "--mapping", path, "--sample")
	if len(h.calls) > 0 {
		t.Fatalf("ran sandbox commands %v", h.calls)
	}
}

func TestMixedHostAndSandboxStatus(t *testing.T) {
	h := hostFixture(t, `{"gamma":{"sandbox":"worker-c","sandboxId":"id-c","githubApp":"example-gamma","repository":"example/product","slackBotUser":"U123"},"sleeping":{"sandbox":"worker-d","sandboxId":"id-d","githubApp":"example-d","repository":"example/product","slackBotUser":"U124"}}`)
	h.boxes = `[{"name":"worker-c","id":"id-c","status":"running"},{"name":"worker-d","id":"id-d","status":"stopped"}]`
	hostCLI(t, h, 0, "enroll", "observer", "--host", "--workspace", h.host, "--apply")
	path := filepath.Join(filepath.Dir(h.team), "mapping.json")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"observer":{"host":%q}}`, h.host)), 0600); err != nil {
		t.Fatal(err)
	}
	var result AgentInspection
	if err := json.Unmarshal([]byte(hostCLI(t, h, 0, "status", "--mapping", path)), &result); err != nil {
		t.Fatal(err)
	}
	a := result.Agents
	if len(a) != 3 || !a[0].Verified || a[0].Capabilities != nil || a[1].Capabilities == nil || a[1].Capabilities.Observation != "authorized" || a[2].Verified || !strings.Contains(strings.Join(a[2].Diagnostics, " "), "stopped") {
		t.Fatalf("%+v", a)
	}
}
