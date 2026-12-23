package factory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdoptionRejectsDuplicateOwnership(t *testing.T) {
	for _, field := range []string{"target", "sandbox", "sandboxId", "githubApp", "slackBotUser"} {
		t.Run(field, func(t *testing.T) {
			h := adoptionFixture(t)
			ctx := context.Background()
			if _, err := h.service.ApplyAdoption(ctx, h.plan(t, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c"})); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(h.team, "team", "agents.json")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var inventory Metadata
			if err := json.Unmarshal(data, &inventory); err != nil {
				t.Fatal(err)
			}
			// Each case isolates one conflict with gamma's existing ownership.
			candidate := map[string]string{"githubApp": "example-epsilon", "slackBotUser": "U456", "repository": "example/product"}
			target, id := "worker-d", "id-d"
			switch field {
			case "target":
				target, id = "worker-c", "id-c"
			case "sandbox":
				owner := metadataObject(inventory["gamma"])
				owner["sandboxId"] = jsonString("previous-id")
				inventory["gamma"], _ = json.Marshal(owner)
				target, id = "worker-c", "id-c"
			case "sandboxId":
				owner := metadataObject(inventory["gamma"])
				owner["sandbox"] = jsonString("previous-name")
				inventory["gamma"], _ = json.Marshal(owner)
				target, id = "worker-c", "id-c"
			case "githubApp":
				candidate[field] = "example-gamma"
			case "slackBotUser":
				candidate[field] = "U123"
			}
			inventory["epsilon"], _ = json.Marshal(candidate)
			before, _ := json.Marshal(inventory)
			if err := os.WriteFile(path, before, 0600); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := h.service.PlanAdoption(ctx, h.team, "epsilon", AdoptInput{Sandbox: target, SandboxID: id})
			if err != nil {
				t.Fatal(err)
			}
			_, err = h.service.ApplyAdoption(ctx, plan)
			after, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			next, statErr := os.Stat(path)
			if statErr != nil {
				t.Fatal(statErr)
			}
			if err == nil {
				t.Errorf("accepted duplicate %s ownership", field)
			}
			if string(before) != string(after) || !os.SameFile(info, next) {
				t.Error("rejected adoption must preserve inventory bytes and inode")
			}
		})
	}
}

func TestLaunchRejectsInventoryDriftDuringVerification(t *testing.T) {
	for _, change := range []string{"target", "identity", "settings"} {
		t.Run(change, func(t *testing.T) {
			h := adoptionFixture(t)
			ctx := context.Background()
			if _, err := h.service.ApplyAdoption(ctx, h.plan(t, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c"})); err != nil {
				t.Fatal(err)
			}
			base := h.service.Runner
			mutated, attached := false, false
			h.service.Runner = RunnerFunc(func(child context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
				if program == "sbx" && args[0] == "run" {
					attached = true
					return nil, nil
				}
				out, err := base.Run(child, program, args, options)
				if program == "sbx" && args[0] == "exec" && strings.Contains(strings.Join(args, " "), "factory-slack-verify") {
					mutated = true
					if change == "settings" {
						if err := os.WriteFile(filepath.Join(h.team, "factory.json"), []byte(strings.Replace(adoptSettings, "C123", "C999", 1)), 0600); err != nil {
							t.Fatal(err)
						}
					} else {
						path := filepath.Join(h.team, "team", "agents.json")
						data, err := os.ReadFile(path)
						if err != nil {
							t.Fatal(err)
						}
						var inventory Metadata
						if err := json.Unmarshal(data, &inventory); err != nil {
							t.Fatal(err)
						}
						record := metadataObject(inventory["gamma"])
						if change == "target" {
							record["sandbox"] = jsonString("worker-d")
							record["sandboxId"] = jsonString("id-d")
						} else {
							record["githubApp"] = jsonString("different-app")
						}
						inventory["gamma"], _ = json.Marshal(record)
						data, _ = json.Marshal(inventory)
						if err := os.WriteFile(path, data, 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				return out, err
			})
			err := h.service.Launch(ctx, ctx, h.team, "gamma", nil, nil, nil)
			if !mutated {
				t.Fatal("verification interleaving was not exercised")
			}
			if err == nil || attached {
				t.Fatalf("inventory drift accepted: attached=%v, error=%v", attached, err)
			}
		})
	}
}
