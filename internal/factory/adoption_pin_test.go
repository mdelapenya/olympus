package factory

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFinalProbeReplacementRejected(t *testing.T) {
	for _, operation := range []string{"verify", "inspect", "status", "all status", "discover", "adopt"} {
		t.Run(operation, func(t *testing.T) {
			h := adoptionFixture(t)
			ctx := context.Background()
			plan := h.plan(t, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c"})
			if operation != "adopt" {
				if _, err := h.service.ApplyAdoption(ctx, plan); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(h.team, "team", "agents.json")
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			base := h.service.Runner
			replaced := false
			h.service.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
				out, err := base.Run(ctx, program, args, options)
				if program == "sbx" && strings.Contains(strings.Join(args, " "), "factory-slack-verify") && err == nil {
					h.boxes = `[{"name":"worker-c","id":"replacement"}]`
					replaced = true
				}
				return out, err
			})
			const diagnostic = "Sandbox identity changed. Discover again and explicitly select its current ID."
			checkInspection := func(result AgentInspection, err error) {
				t.Helper()
				if err != nil || result.Verified || result.Status != "unavailable" || !strings.Contains(strings.Join(result.Diagnostics, " "), diagnostic) {
					t.Fatalf("replacement inspection: %+v, %v", result, err)
				}
			}
			switch operation {
			case "verify":
				if err := h.service.Verify(ctx, h.team, "gamma"); err == nil || err.Error() != diagnostic {
					t.Fatalf("replacement verification returned %v", err)
				}
			case "inspect":
				checkInspection(h.service.InspectAgent(ctx, h.team, "gamma"))
			case "status":
				checkInspection(h.service.AgentStatus(ctx, h.team, "gamma"))
			case "all status":
				result, err := h.service.AgentStatus(ctx, h.team, "")
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, agent := range result.Agents {
					if agent.Name == "gamma" {
						found = true
						checkInspection(agent, nil)
					}
				}
				if !found {
					t.Fatal("status omitted enrolled agent")
				}
			case "discover":
				result, err := h.service.Discover(ctx, h.team, "")
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, row := range result.Rows {
					if row.Name == "gamma" {
						found = true
						if !strings.Contains(strings.Join(row.Issues, " "), diagnostic) {
							t.Fatalf("replacement discovery: %+v", row)
						}
					}
				}
				if !found {
					t.Fatal("discovery omitted enrolled agent")
				}
			case "adopt":
				if _, err := h.service.ApplyAdoption(ctx, plan); err == nil || !strings.Contains(err.Error(), diagnostic) {
					t.Fatalf("replacement adoption returned %v", err)
				}
			}
			if !replaced {
				t.Fatal("final Slack probe was not exercised")
			}
			after, err := os.ReadFile(path)
			if err != nil || string(before) != string(after) {
				t.Fatalf("verification changed inventory: %v", err)
			}
		})
	}
}
