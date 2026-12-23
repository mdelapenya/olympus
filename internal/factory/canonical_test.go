package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCanonicalHelpAndArguments(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		code     int
		contains string
	}{
		{nil, 0, "agent enroll"},
		{[]string{"agent", "list", "--team", "x", "--team", "y"}, 1, "Repeated option"},
		{[]string{"agent", "enroll", "x", "--team", "y", "--sandbox", "a", "--apply"}, 1, "--sandbox-id"},
	} {
		var out, stderr bytes.Buffer
		code := RunCanonical(context.Background(), tc.args, strings.NewReader(""), &out, &stderr, Deps{})
		if code != tc.code || !strings.Contains(out.String()+stderr.String(), tc.contains) {
			t.Errorf("%v: code %d, stdout %q stderr %q", tc.args, code, out.String(), stderr.String())
		}
	}
}

func TestCanonicalValidationBeforeTools(t *testing.T) {
	deps := Deps{FactoryRoot: t.TempDir(), Runner: RunnerFunc(func(context.Context, string, []string, ExecOptions) ([]byte, error) {
		t.Fatal("invalid arguments invoked a tool")
		return nil, nil
	})}
	for _, args := range [][]string{
		{"agent", "nonsense"}, {"agent", "verify", "x", "--team=t", "--unexpected"}, {"agent", "list", "--team=t", "--format=xml"},
		{"agent", "inspect", "x", "--team=t", "--format=json"}, {"agent", "status", "--team=t", "--apply"},
		{"agent", "enroll", "x", "--team=t", "--sandbox=a", "--host"}, {"agent", "enroll", "x", "--team=t", "--sandbox=a", "--repo=a"},
		{"agent", "enroll", "x", "--team=t", "--sandbox=a", "--apply"}, {"agent", "list", "t", "--team=t"},
		{"agent", "run", "x", "--team=t", "extra"}, {"agent", "list", "--team"}, {"agent", "list", "--team= ", "-x"},
		{"agent", "list", "--team=t", "--format"}, {"agent", "list", "--team=t", "--format=human", "--format=tsv"},
		{"agent", "enroll", "x", "--team=t", "--apply=true"}, {"agent", "list", "--team="}, {"agent", "list", "--team", "--format=tsv"},
		{"init"}, {"init", "t", "--team=t"}, {"init", "t", "--github-org=a", "--github-org=b"},
	} {
		var out, stderr bytes.Buffer
		if code := RunCanonical(context.Background(), args, nil, &out, &stderr, deps); code != 1 || stderr.Len() == 0 {
			t.Errorf("%q: code %d, %q %q", args, code, &out, &stderr)
		}
	}
	for _, args := range [][]string{{"agent"}, {"agent", "enroll", "--help"}, {"init", "--help"}, {"sandbox", "bind-slack", "--help"}, {"github", "install-provider", "--help"}} {
		var out, stderr bytes.Buffer
		if code := RunCanonical(context.Background(), args, nil, &out, &stderr, deps); code != 0 || !strings.Contains(out.String(), "Usage:") || strings.Contains(out.String(), "factory") {
			t.Errorf("help %q: %d %q %q", args, code, &out, &stderr)
		}
	}
}

func TestCanonicalListExactTSVAndCwd(t *testing.T) {
	team, deps := fixture(t)
	if err := os.WriteFile(filepath.Join(team, "team", "agents.json"), []byte(`{"z":{"githubApp":"last","future":true},"a-2":{"githubApp":"two"},"a":{"githubApp":"first"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var old, out, stderr bytes.Buffer
	if Run(context.Background(), []string{"roster", "--", team}, nil, &old, &stderr, deps) != 0 {
		t.Fatal(&stderr)
	}
	for _, args := range [][]string{{"agent", "list", "--team=" + team, "--format=tsv"}, {"agent", "list", "--format", "tsv", "--team", team}} {
		out.Reset()
		stderr.Reset()
		if RunCanonical(context.Background(), args, nil, &out, &stderr, deps) != 0 || out.String() != old.String() {
			t.Fatalf("TSV %q %q vs %q", &out, &stderr, &old)
		}
	}
	t.Chdir(team)
	out.Reset()
	stderr.Reset()
	if RunCanonical(context.Background(), []string{"agent", "list", "--format=tsv"}, nil, &out, &stderr, deps) != 0 || out.String() != old.String() {
		t.Fatalf("cwd %q %q", &out, &stderr)
	}
	child := filepath.Join(team, "child")
	os.Mkdir(child, 0700)
	t.Chdir(child)
	deps.Runner = RunnerFunc(func(context.Context, string, []string, ExecOptions) ([]byte, error) { return []byte(team), nil })
	out.Reset()
	stderr.Reset()
	if RunCanonical(context.Background(), []string{"agent", "list"}, nil, &out, &stderr, deps) != 1 || !strings.Contains(stderr.String(), "Specify --team") {
		t.Fatalf("child %q %q", &out, &stderr)
	}
}

func TestCanonicalAdoptionPreviewApplyAndReplacement(t *testing.T) {
	h := adoptionFixture(t)
	deps := Deps{FactoryRoot: h.service.FactoryRoot, Runner: h.service.Runner}
	args := []string{"agent", "enroll", "--team=" + h.team, "gamma", "--sandbox=worker-c", "--runtime=claude", "--role=builder"}
	var out, stderr bytes.Buffer
	if RunCanonical(context.Background(), args, nil, &out, &stderr, deps) != 0 {
		t.Fatal(&stderr)
	}
	if !strings.Contains(out.String(), "--sandbox-id 'id-c'") || !strings.Contains(out.String(), "--runtime 'claude'") || !strings.Contains(out.String(), "--role 'builder'") || !strings.Contains(out.String(), " --apply") {
		t.Fatalf("preview %q", &out)
	}
	before, _ := os.ReadFile(filepath.Join(h.team, "team", "agents.json"))
	if strings.Contains(string(before), `"sandbox"`) {
		t.Fatal("preview wrote inventory")
	}
	for _, c := range h.calls {
		if c[0] != "ls" {
			t.Fatalf("preview side effect %q", c)
		}
	}
	args = append(args, "--sandbox-id=id-c", "--apply")
	out.Reset()
	stderr.Reset()
	if RunCanonical(context.Background(), args, nil, &out, &stderr, deps) != 0 {
		t.Fatal(&stderr)
	}
	after, _ := os.ReadFile(filepath.Join(h.team, "team", "agents.json"))
	if !strings.Contains(string(after), `"sandbox": "worker-c"`) {
		t.Fatalf("apply %s", after)
	}
	h.boxes = `[{"name":"worker-c","id":"replacement"}]`
	out.Reset()
	stderr.Reset()
	if RunCanonical(context.Background(), args, nil, &out, &stderr, deps) != 1 {
		t.Fatal("replacement accepted")
	}
	current, _ := os.ReadFile(filepath.Join(h.team, "team", "agents.json"))
	if !bytes.Equal(after, current) {
		t.Fatal("replacement changed inventory")
	}
}

func TestCanonicalOptionsAndShellForwarding(t *testing.T) {
	operands, values, e := canonicalOptions([]string{"--team=t", "--runtime=claude", "--", "-name", "--literal"}, "--team --runtime", nil)
	if e != nil || !reflect.DeepEqual(operands, []string{"-name", "--literal"}) {
		t.Fatal(operands, e)
	}
	got := canonicalForward("onboard", operands, values)
	if !reflect.DeepEqual(got, []string{"onboard", "--runtime=claude", "--team=t", "--", "-name", "--literal"}) {
		t.Fatal(got)
	}
	var out, stderr bytes.Buffer
	RunCanonical(context.Background(), []string{"agent", "list", "--bad\n\x1b=yes"}, nil, &out, &stderr, Deps{})
	if strings.ContainsAny(strings.TrimSuffix(stderr.String(), "\n"), "\n\x1b") {
		t.Fatal("unsafe diagnostic", stderr.String())
	}
}

func TestCanonicalNewSandboxEnrollmentOptions(t *testing.T) {
	team, workspace, deps := onboardFixture(t)
	args := []string{"agent", "enroll", "--team=" + team, "--repo=service", "--workspace", workspace, "builder", "--role=reviewer", "--runtime=claude", "--github-app=custom-builder", "--credentials-dir=/synthetic/credentials", "--app-id=123", "--installation-id=456", "--key=/synthetic/key", "--slack-app-token-file=/synthetic/app", "--slack-bot-token-file=/synthetic/bot", "--slack-bot-user=U123"}
	var out, stderr bytes.Buffer
	if RunCanonical(context.Background(), args, nil, &out, &stderr, deps) != 0 {
		t.Fatal(&stderr)
	}
	var plan map[string]any
	if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	if plan["runtime"] != "claude" || plan["role"] != "reviewer" || plan["repository"] != "example/service" {
		t.Fatalf("options lost %s", &out)
	}
	if _, err := os.Stat(filepath.Join(team, "team", "agents.json")); !os.IsNotExist(err) {
		t.Fatal("new sandbox preview wrote inventory", err)
	}
}

func TestCanonicalHostAndReadOnlyViews(t *testing.T) {
	for _, runtime := range []string{"codex", "claude"} {
		t.Run(runtime, func(t *testing.T) {
			h := adoptionFixture(t)
			h.host = filepath.Join(filepath.Dir(h.team), "host checkout")
			os.Mkdir(h.host, 0700)
			deps := Deps{FactoryRoot: h.service.FactoryRoot, Runner: h.service.Runner}
			args := []string{"agent", "enroll", "gamma", "--team=" + h.team, "--host", "--workspace=" + h.host, "--runtime=" + runtime}
			var out, stderr bytes.Buffer
			if RunCanonical(context.Background(), args, nil, &out, &stderr, deps) != 0 {
				t.Fatal(&stderr)
			}
			if !strings.Contains(out.String(), `"runtime":"`+runtime+`"`) || !strings.Contains(out.String(), h.host) {
				t.Fatalf("host preview %q", &out)
			}
			out.Reset()
			stderr.Reset()
			if RunCanonical(context.Background(), append(args, "--apply"), nil, &out, &stderr, deps) != 0 {
				t.Fatal(&stderr)
			}
			if len(h.calls) != 0 {
				t.Fatal("host enrollment executed target command")
			}
			for _, view := range [][]string{{"inspect", "gamma"}, {"status"}, {"status", "gamma"}} {
				out.Reset()
				stderr.Reset()
				cmd := append([]string{"agent"}, view...)
				cmd = append(cmd, "--team="+h.team)
				if RunCanonical(context.Background(), cmd, nil, &out, &stderr, deps) != 0 || !json.Valid(out.Bytes()) {
					t.Fatalf("view %q %q %q", view, &out, &stderr)
				}
			}
		})
	}
	h := adoptionFixture(t)
	deps := Deps{FactoryRoot: h.service.FactoryRoot, Runner: h.service.Runner}
	for _, format := range []string{"json", "human"} {
		var out, stderr bytes.Buffer
		if RunCanonical(context.Background(), []string{"agent", "discover", "--team=" + h.team, "--format=" + format}, nil, &out, &stderr, deps) != 0 {
			t.Fatal(&stderr)
		}
		if format == "json" && !json.Valid(out.Bytes()) || format == "human" && !strings.Contains(out.String(), "NAME  RUNTIME  TARGET") {
			t.Fatalf("discovery %s %q", format, &out)
		}
	}
}
