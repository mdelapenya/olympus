package factory

import (
	"context"
	"encoding/json"
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const adoptSettings = `{"version":1,"upstreamCommit":"0123456789012345678901234567890123456789","team":{"githubOrganization":"example","slackWorkspaceId":"T123","slackChannelId":"C123"}}`
const adoptRecord = `{"githubApp":"example-gamma","repository":"example/product","slackBotUser":"U123","profile":{"future":true}}`
const adoptBindings = `{"custom_secrets":[{"env":"SLACK_APP_TOKEN","placeholder":"sbx-cs-app"},{"env":"SLACK_BOT_TOKEN","placeholder":"sbx-cs-bot"}]}`

type adoptionHarness struct {
	service               Service
	team, boxes, bindings string
	calls                 [][]string
	fail                  string
	host                  string
}

func adoptionFixture(t *testing.T) *adoptionHarness {
	t.Helper()
	team, deps := fixture(t)
	h := &adoptionHarness{team: team, boxes: `[{"name":"alpha","id":"id-a"},{"name":"beta","id":"id-b"},{"name":"worker-c","id":"id-c"},{"name":"worker-d","id":"id-d"}]`, bindings: adoptBindings}
	h.service = Service{FactoryRoot: deps.FactoryRoot}
	gitDir := filepath.Join(team, ".git")
	if err := os.Mkdir(gitDir, 0700); err != nil {
		t.Fatal(err)
	}
	h.service.Runner = RunnerFunc(func(_ context.Context, program string, args []string, _ ExecOptions) ([]byte, error) {
		if program == "git" {
			if len(args) >= 4 && args[1] == team && args[3] == "--git-common-dir" {
				return []byte(gitDir), nil
			}
			if len(args) >= 4 && args[1] == team && strings.Contains(strings.Join(args, " "), "--git-common-dir") {
				return []byte(gitDir), nil
			}
			if len(args) == 4 && args[3] == "--show-toplevel" && (args[1] == team || args[1] == h.host) {
				return []byte(args[1]), nil
			}
			t.Fatalf("unexpected git probe %q", args)
		}
		if program != "sbx" {
			t.Fatalf("unexpected program %s", program)
		}
		h.calls = append(h.calls, append([]string{}, args...))
		if h.fail != "" && args[0] == h.fail {
			return nil, errors.New("private failure")
		}
		switch args[0] {
		case "ls":
			return []byte(h.boxes), nil
		case "secret":
			if len(args) < 2 || args[1] != "ls" {
				t.Fatalf("provisioning %q", args)
			}
			return []byte(h.bindings), nil
		case "exec":
			if h.fail == "tools" && strings.Contains(strings.Join(args, " "), slackToolsMissing) {
				return []byte(slackToolsMissing), nil
			}
			return nil, nil
		default:
			t.Fatalf("mutation %q", args)
		}
		return nil, nil
	})
	for path, data := range map[string]string{"factory.json": adoptSettings, "team/agents.json": `{"gamma":` + adoptRecord + `,"other":{"githubApp":"other","future":42}}`} {
		if err := os.WriteFile(filepath.Join(team, path), []byte(data), 0640); err != nil {
			t.Fatal(err)
		}
	}
	return h
}
func (h *adoptionHarness) plan(t *testing.T, input AdoptInput) AdoptionPlan {
	t.Helper()
	p, err := h.service.PlanAdoption(context.Background(), h.team, "gamma", input)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
func TestAdoptionAtomicReadOnlyAndRetry(t *testing.T) {
	h := adoptionFixture(t)
	ctx := context.Background()
	p := h.plan(t, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c", Runtime: "claude"})
	if p.Record.Sandbox != "worker-c" || p.Record.Runtime != "claude" {
		t.Fatalf("plan %#v", p.Record)
	}
	record, err := h.service.ApplyAdoption(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if record != p.Record {
		t.Fatal("wrong record")
	}
	path := filepath.Join(h.team, "team", "agents.json")
	before, _ := os.ReadFile(path)
	info, _ := os.Stat(path)
	if !strings.Contains(string(before), `"future": true`) || !strings.Contains(string(before), `"future": 42`) {
		t.Fatalf("lost metadata %s", before)
	}
	if _, err = h.service.ApplyAdoption(ctx, p); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	next, _ := os.Stat(path)
	if string(before) != string(after) || !os.SameFile(info, next) || info.Mode() != next.Mode() {
		t.Fatal("retry changed bytes, inode or mode")
	}
	if info.Mode().Perm() != 0640 {
		t.Fatalf("mode %o", info.Mode())
	}
	for _, call := range h.calls {
		if call[0] == "exec" && !strings.Contains(strings.Join(call, " "), "worker-c") {
			t.Fatalf("handle used as target: %q", call)
		}
	}
	h.boxes = `[{"name":"worker-c","id":"replacement"}]`
	if _, err = h.service.ApplyAdoption(ctx, p); err == nil {
		t.Fatal("stale retry accepted")
	}
	after, _ = os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("stale retry wrote inventory")
	}
}
func TestAdoptionFailuresLeaveFilesUnchanged(t *testing.T) {
	for _, failure := range []string{"missing id", "replacement", "missing binding", "missing tools", "probe", "settings", "inventory", "tamper", "mapping conflict"} {
		t.Run(failure, func(t *testing.T) {
			h := adoptionFixture(t)
			ctx := context.Background()
			input := AdoptInput{Sandbox: "worker-c", SandboxID: "id-c"}
			if failure == "missing id" {
				input.SandboxID = ""
			}
			p := h.plan(t, input)
			path := filepath.Join(h.team, "team", "agents.json")
			switch failure {
			case "replacement":
				h.boxes = `[{"name":"worker-c","id":"replacement"}]`
			case "missing binding":
				h.bindings = `{}`
			case "missing tools":
				h.fail = "tools"
			case "probe":
				h.fail = "exec"
			case "settings":
				os.WriteFile(filepath.Join(h.team, "factory.json"), []byte(strings.Replace(adoptSettings, "C123", "C999", 1)), 0600)
			case "inventory":
				os.WriteFile(path, []byte(`{}`), 0600)
			case "tamper":
				p.Record.Runtime = "claude"
			case "mapping conflict":
				mappingDir, _ := canonicalPath(t.TempDir())
				m := filepath.Join(mappingDir, "mapping.json")
				os.WriteFile(m, []byte(`{"gamma":{"sandbox":"worker-c","sandboxId":"id-c"}}`), 0600)
				p = h.plan(t, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c", Mapping: m})
				os.WriteFile(m, []byte(`{"gamma":{"sandbox":"worker-c","sandboxId":"changed"}}`), 0600)
			}
			before, _ := os.ReadFile(path)
			_, err := h.service.ApplyAdoption(ctx, p)
			if err == nil {
				t.Fatal("expected failure")
			}
			after, _ := os.ReadFile(path)
			if string(before) != string(after) {
				t.Fatal("inventory changed on failure")
			}
			entries, _ := os.ReadDir(filepath.Join(h.team, "team"))
			if len(entries) != 1 {
				t.Fatalf("provisional files %v", entries)
			}
		})
	}
}
func TestAdoptionExplicitModesAndHost(t *testing.T) {
	for _, runtime := range []string{"codex", "claude"} {
		t.Run(runtime, func(t *testing.T) {
			h := adoptionFixture(t)
			h.host = filepath.Join(filepath.Dir(h.team), "product")
			os.Mkdir(h.host, 0755)
			p := h.plan(t, AdoptInput{Host: true, Workspace: h.host, Runtime: runtime})
			if p.Record.Host != h.host || p.Record.Sandbox != "" || p.Record.Runtime != runtime {
				t.Fatal(p.Record)
			}
			if _, err := h.service.ApplyAdoption(context.Background(), p); err != nil {
				t.Fatal(err)
			}
			if len(h.calls) != 0 {
				t.Fatalf("host executed sandbox commands %v", h.calls)
			}
			if err := h.service.Launch(context.Background(), context.Background(), h.team, "gamma", nil, nil, nil); err == nil || !strings.Contains(err.Error(), "Host") {
				t.Fatalf("host launch %v", err)
			}
			if len(h.calls) != 0 {
				t.Fatal("host execution")
			}
		})
	}
	h := adoptionFixture(t)
	for _, input := range []AdoptInput{{}, {Host: true, Sandbox: "alpha"}, {Host: true}, {Sandbox: "worker-c", Workspace: h.team}, {Sandbox: "worker-c", SandboxID: "wrong"}, {Sandbox: "gamma"}, {Sandbox: "../bad"}, {Sandbox: "worker-c", Runtime: "host"}} {
		if _, err := h.service.PlanAdoption(context.Background(), h.team, "gamma", input); err == nil {
			t.Fatalf("accepted %#v", input)
		}
	}
}
func TestDiscoveryIdentityAndProfiles(t *testing.T) {
	h := adoptionFixture(t)
	os.Mkdir(filepath.Join(h.team, "team", "profile-only"), 0755)
	inventory := map[string]any{}
	for _, row := range []struct{ name, sandbox, id, runtime string }{{"alpha", "alpha", "id-a", "codex"}, {"beta", "beta", "id-b", "claude"}, {"gamma", "worker-c", "old-id", "codex"}, {"delta", "worker-d", "id-d", "claude"}} {
		inventory[row.name] = map[string]string{"sandbox": row.sandbox, "sandboxId": row.id, "runtime": row.runtime}
	}
	b, _ := json.Marshal(inventory)
	os.WriteFile(filepath.Join(h.team, "team", "agents.json"), b, 0600)
	report, err := h.service.Discover(context.Background(), h.team, "")
	if err != nil {
		t.Fatal(err)
	}
	statuses := map[string]string{}
	for _, row := range report.Rows {
		statuses[row.Name] = row.Status
	}
	if !reflect.DeepEqual(statuses, map[string]string{"alpha": "matched", "beta": "matched", "gamma": "changed-ID", "delta": "matched", "profile-only": "missing"}) {
		t.Fatal(statuses)
	}
	for _, boxes := range []string{`[{"name":"alpha","id":"one"},{"name":"alpha","id":"two"}]`, `[{"name":"alpha","id":"one"},{"name":"beta","id":"one"}]`} {
		h.boxes = boxes
		report, err = h.service.Discover(context.Background(), h.team, "")
		if err != nil || len(report.Issues) == 0 {
			t.Fatalf("ambiguous: %#v %v", report, err)
		}
		if _, err = h.service.PlanAdoption(context.Background(), h.team, "new", AdoptInput{Sandbox: "alpha"}); err == nil {
			t.Fatal("ambiguous adoption")
		}
	}
	h.boxes = `[{"name":"worker-c","id":"id-c","status":"stopped"}]`
	if _, err = h.service.PlanAdoption(context.Background(), h.team, "new", AdoptInput{Sandbox: "worker-c"}); err == nil {
		t.Fatal("stopped adoption")
	}
	h.fail = "ls"
	report, err = h.service.Discover(context.Background(), h.team, "")
	if err != nil || len(report.Issues) == 0 {
		t.Fatal("missing sbx not diagnosed")
	}
}
func TestAdoptionRejectUnsafeFilesAndStaleEnrollment(t *testing.T) {
	h := adoptionFixture(t)
	path := filepath.Join(h.team, "team", "agents.json")
	target := filepath.Join(filepath.Dir(h.team), "inventory")
	os.Rename(path, target)
	os.Symlink(target, path)
	if _, err := h.service.PlanAdoption(context.Background(), h.team, "gamma", AdoptInput{Sandbox: "worker-c"}); err == nil {
		t.Fatal("symlink accepted")
	}
	os.Remove(path)
	os.Rename(target, path)
	os.WriteFile(path, []byte(`{"gamma":{"sandbox":"worker-c","sandboxId":"old"}}`), 0600)
	if _, err := h.service.PlanAdoption(context.Background(), h.team, "gamma", AdoptInput{Sandbox: "worker-c"}); err == nil {
		t.Fatal("stale enrollment silently repaired")
	}
}

func TestAdoptionRejectsFIFOAndHostReplacement(t *testing.T) {
	h := adoptionFixture(t)
	ctx := context.Background()
	path := filepath.Join(h.team, "team", "agents.json")
	os.Remove(path)
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.PlanAdoption(ctx, h.team, "gamma", AdoptInput{Sandbox: "worker-c"}); err == nil {
		t.Fatal("FIFO accepted")
	}
	os.Remove(path)
	os.WriteFile(path, []byte(`{"gamma":`+adoptRecord+`}`), 0600)
	h.host = filepath.Join(filepath.Dir(h.team), "product")
	os.Mkdir(h.host, 0755)
	p := h.plan(t, AdoptInput{Host: true, Workspace: h.host})
	os.Rename(h.host, h.host+"-old")
	os.Mkdir(h.host, 0755)
	before, _ := os.ReadFile(path)
	if _, err := h.service.ApplyAdoption(ctx, p); err == nil {
		t.Fatal("replacement host accepted")
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("replacement host wrote inventory")
	}
}

func TestAdoptedLaunchUsesPinnedIndependentSandbox(t *testing.T) {
	h := adoptionFixture(t)
	ctx := context.Background()
	p := h.plan(t, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c"})
	if _, err := h.service.ApplyAdoption(ctx, p); err != nil {
		t.Fatal(err)
	}
	h.calls = nil
	base := h.service.Runner
	attachCtx := context.WithValue(ctx, struct{}{}, "attach")
	attached := false
	h.service.Runner = RunnerFunc(func(child context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
		if program == "sbx" && args[0] == "run" {
			attached = true
			if child != attachCtx || !options.Inherit || args[2] != "worker-c" {
				t.Fatalf("attachment context/target lost %q", args)
			}
			return nil, nil
		}
		return base.Run(child, program, args, options)
	})
	if err := h.service.Launch(ctx, attachCtx, h.team, "gamma", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !attached {
		t.Fatal("not attached")
	}
	for _, call := range h.calls {
		for _, arg := range call {
			if arg == "gamma" {
				t.Fatalf("handle used as target %q", call)
			}
		}
	}
	h.boxes = `[{"name":"worker-c","id":"replaced"}]`
	attached = false
	if err := h.service.Launch(ctx, attachCtx, h.team, "gamma", nil, nil, nil); err == nil || attached {
		t.Fatal("attached to replacement")
	}
}

func TestDiscoveryPrivateEvidenceAndConflict(t *testing.T) {
	h := adoptionFixture(t)
	ctx := context.Background()
	mappingDir, _ := canonicalPath(t.TempDir())
	mapping := filepath.Join(mappingDir, "mapping.json")
	os.WriteFile(mapping, []byte(`{"external":{"sandbox":"alpha","sandboxId":"id-a"}}`), 0600)
	report, err := h.service.Discover(ctx, h.team, mapping)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range report.Rows {
		if row.Name == "external" {
			found = true
			if row.Status != "missing" || len(row.Issues) == 0 {
				t.Fatal(row)
			}
		}
	}
	if !found {
		t.Fatal("mapping-only handle omitted")
	}
	p := h.plan(t, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c"})
	if _, err = h.service.ApplyAdoption(ctx, p); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(mapping, []byte(`{"gamma":{"sandbox":"alpha","sandboxId":"id-a"}}`), 0600)
	if _, err = h.service.Discover(ctx, h.team, mapping); err == nil {
		t.Fatal("mapping replaced pinned target")
	}
}

func TestAdoptionRechecksIdentityAfterProbes(t *testing.T) {
	h := adoptionFixture(t)
	ctx := context.Background()
	p := h.plan(t, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c"})
	path := filepath.Join(h.team, "team", "agents.json")
	before, _ := os.ReadFile(path)
	base := h.service.Runner
	h.service.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
		out, err := base.Run(ctx, program, args, options)
		if program == "sbx" && args[0] == "exec" {
			h.boxes = `[{"name":"worker-c","id":"replaced-during-probe"}]`
		}
		return out, err
	})
	if _, err := h.service.ApplyAdoption(ctx, p); err == nil {
		t.Fatal("identity change during probes accepted")
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("failed verification wrote inventory")
	}
}

func TestFirstAdoptionDiscoversInstalledIdentityWithoutProvisioning(t *testing.T) {
	for _, scenario := range []string{"success", "missing binding", "ambiguous grants", "identity changed"} {
		t.Run(scenario, func(t *testing.T) {
			h := adoptionFixture(t)
			ctx := context.Background()
			path := filepath.Join(h.team, "team", "agents.json")
			os.Remove(path)
			base := h.service.Runner
			if scenario == "missing binding" {
				h.bindings = `{}`
			}
			h.service.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
				out, err := base.Run(ctx, program, args, options)
				if err != nil {
					return out, err
				}
				joined := strings.Join(args, " ")
				if program == "sbx" && args[0] == "exec" {
					switch {
					case strings.Contains(joined, "query={viewer{login}}"):
						if scenario == "identity changed" {
							h.boxes = `[{"name":"worker-c","id":"replacement"}]`
						}
						return []byte("example-existing[bot]\n"), nil
					case strings.Contains(joined, "/installation/repositories?per_page=100"):
						if scenario == "ambiguous grants" {
							return []byte(`{"total_count":2,"repositories":[{"full_name":"example/product"},{"full_name":"example/other"}]}`), nil
						}
						return []byte(`{"total_count":1,"repositories":[{"full_name":"example/product"}]}`), nil
					case strings.Contains(joined, "adoption-slack-identity"):
						return []byte("U123\n"), nil
					}
				}
				return out, err
			})
			p, err := h.service.PlanAdoption(ctx, h.team, "epsilon", AdoptInput{Sandbox: "worker-c", SandboxID: "id-c", Runtime: "claude"})
			if scenario != "success" {
				if err == nil {
					t.Fatal("expected discovery rejection")
				}
				if _, e := os.Stat(path); !errors.Is(e, os.ErrNotExist) {
					t.Fatal("failed preview created inventory")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.Record.GitHubApp != "example-existing" || p.Record.Repository != "example/product" || p.Record.SlackBotUser != "U123" {
				t.Fatal(p.Record)
			}
			record, err := h.service.ApplyAdoption(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			if record.Sandbox != "worker-c" || record.SandboxID != "id-c" || record.Runtime != "claude" {
				t.Fatal(record)
			}
			contents, _ := os.ReadFile(path)
			var records Metadata
			if json.Unmarshal(contents, &records) != nil || len(records) != 1 || records["epsilon"] == nil {
				t.Fatal(string(contents))
			}
		})
	}
}
