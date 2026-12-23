package factory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSandboxNamesAdoptionAndLegacyCLI(t *testing.T) {
	for _, name := range []string{"worker-c", "worker.c", "Worker-C", "7-worker", "worker--c", "worker.", strings.Repeat("w", 64)} {
		t.Run(name, func(t *testing.T) {
			h := adoptionFixture(t)
			boxes, _ := json.Marshal([]map[string]string{{"name": name, "id": "id-c"}, {"name": "unrelated.box", "id": "unrelated-id"}})
			h.boxes = string(boxes)
			mappingDir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			mapping := filepath.Join(mappingDir, "mapping.json")
			data, _ := json.Marshal(map[string]any{"gamma": map[string]string{"sandbox": name, "sandboxId": "id-c"}})
			if err := os.WriteFile(mapping, data, 0600); err != nil {
				t.Fatal(err)
			}
			p := h.plan(t, AdoptInput{Sandbox: name, SandboxID: "id-c", Mapping: mapping})
			if _, err := h.service.ApplyAdoption(context.Background(), p); err != nil {
				t.Fatal(err)
			}
			report, err := h.service.Discover(context.Background(), h.team, mapping)
			if err != nil {
				t.Fatal(err)
			}
			found, unrelated := false, false
			for _, row := range report.Rows {
				if row.Name == "gamma" {
					found = row.Status == "matched" && row.Sandbox == name
				}
				if row.Sandbox == "unrelated.box" {
					unrelated = true
				}
			}
			if !found || !unrelated {
				t.Fatalf("discovery: %+v", report)
			}
			base := h.service.Runner
			attached := false
			runner := RunnerFunc(func(ctx context.Context, bin string, args []string, options ExecOptions) ([]byte, error) {
				if bin == "sbx" && args[0] == "run" {
					attached = true
					if len(args) < 3 || args[1] != "--name" || args[2] != name {
						t.Fatalf("attach: %q", args)
					}
					return nil, nil
				}
				return base.Run(ctx, bin, args, options)
			})
			deps := Deps{FactoryRoot: h.service.FactoryRoot, Runner: runner}
			runCLI(t, deps, []string{"verify", h.team, "gamma"}, 0, "Verified GitHub and Slack in gamma.\n", "")
			runCLI(t, deps, []string{"run", h.team, "gamma"}, 0, "", "")
			if !attached {
				t.Fatal("legacy run did not attach")
			}
		})
	}
}

func TestSandboxNamesDoNotBroadenHandlesOrUnsafeTargets(t *testing.T) {
	for _, name := range []string{"", "a", "default", ".worker", "-worker", "../worker", "worker/other", "worker_name", "worker+name", "worker name", "worker\nname", "worker;id", "$(id)"} {
		if validSandboxName(name) {
			t.Errorf("accepted unsafe or invalid sandbox %q", name)
		}
	}
	h := adoptionFixture(t)
	for _, name := range []string{"worker.c", "Worker-C", "7-worker", "worker--c"} {
		if _, err := h.service.PlanAdoption(context.Background(), h.team, name, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c"}); err == nil {
			t.Errorf("accepted handle %q", name)
		}
	}
}
