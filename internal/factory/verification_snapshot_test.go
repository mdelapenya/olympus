package factory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInspectionVerifiesCapturedRecord(t *testing.T) {
	h := adoptionFixture(t)
	ctx := context.Background()
	if _, err := h.service.ApplyAdoption(ctx, h.plan(t, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c"})); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(h.team, "team", "agents.json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	captured := strings.Replace(string(original), "example-gamma", "unverified-app", 1)
	if err := os.WriteFile(path, []byte(captured), 0600); err != nil {
		t.Fatal(err)
	}
	base := h.service.Runner
	roots := 0
	h.service.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
		if program == "git" && args[len(args)-1] == "--show-toplevel" {
			roots++
			if roots == 2 {
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
		if program == "sbx" && strings.Contains(strings.Join(args, " "), "unverified-app") {
			return nil, os.ErrPermission
		}
		return base.Run(ctx, program, args, options)
	})
	result, err := h.service.InspectAgent(ctx, h.team, "gamma")
	if err != nil || result.Verified || result.Status != "unavailable" || result.Record.GitHubApp != "unverified-app" {
		t.Fatalf("unverified captured record reported verified: %+v, %v", result, err)
	}
}

func TestReportsRejectMetadataDrift(t *testing.T) {
	for _, operation := range []string{"verify", "inspect", "status", "all status", "discover", "launch", "adopt"} {
		for _, changed := range []string{"record", "settings"} {
			t.Run(operation+"/"+changed, func(t *testing.T) {
				h := adoptionFixture(t)
				ctx := context.Background()
				if _, err := h.service.ApplyAdoption(ctx, h.plan(t, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c"})); err != nil {
					t.Fatal(err)
				}
				base := h.service.Runner
				mutated := false
				h.service.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
					out, err := base.Run(ctx, program, args, options)
					if !mutated && program == "sbx" && strings.Contains(strings.Join(args, " "), "factory-slack-verify") {
						path := filepath.Join(h.team, "team", "agents.json")
						before, e := os.ReadFile(path)
						if e != nil {
							t.Fatal(e)
						}
						after := strings.Replace(string(before), "example-gamma", "replacement-app", 1)
						if changed == "settings" {
							path = filepath.Join(h.team, "factory.json")
							after = strings.Replace(adoptSettings, "C123", "C999", 1)
						}
						if e := os.WriteFile(path, []byte(after), 0600); e != nil {
							t.Fatal(e)
						}
						mutated = true
					}
					return out, err
				})
				diagnostic := "changed during verification"
				check := func(result AgentInspection, err error) {
					t.Helper()
					if err != nil || result.Verified || result.Status != "unavailable" || !strings.Contains(strings.Join(result.Diagnostics, " "), diagnostic) {
						t.Fatalf("drift accepted: %+v, %v", result, err)
					}
				}
				switch operation {
				case "adopt":
					plan := h.plan(t, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c"})
					if _, err := h.service.ApplyAdoption(ctx, plan); err == nil || !strings.Contains(err.Error(), diagnostic) {
						t.Fatalf("drift adoption: %v", err)
					}
				case "verify":
					if err := h.service.Verify(ctx, h.team, "gamma"); err == nil || !strings.Contains(err.Error(), diagnostic) {
						t.Fatalf("drift verification: %v", err)
					}
				case "launch":
					if err := h.service.Launch(ctx, ctx, h.team, "gamma", nil, nil, nil); err == nil || !strings.Contains(err.Error(), diagnostic) {
						t.Fatalf("drift launch: %v", err)
					}
				case "inspect":
					check(h.service.InspectAgent(ctx, h.team, "gamma"))
				case "status":
					check(h.service.AgentStatus(ctx, h.team, "gamma"))
				case "all status":
					result, err := h.service.AgentStatus(ctx, h.team, "")
					if err != nil {
						t.Fatal(err)
					}
					for _, r := range result.Agents {
						if r.Name == "gamma" {
							check(r, nil)
						}
					}
				case "discover":
					result, err := h.service.Discover(ctx, h.team, "")
					if err != nil {
						t.Fatal(err)
					}
					for _, r := range result.Rows {
						if r.Name == "gamma" && (r.Status != "unavailable" || !strings.Contains(strings.Join(r.Issues, " "), diagnostic)) {
							t.Fatalf("drift discovery: %+v", r)
						}
					}
				}
				if !mutated {
					t.Fatal("probe not exercised")
				}
			})
		}
	}
}

// A later row must not leave an earlier row's successful check attached to
// metadata from a report that changed while the remaining rows were probed.
func TestBatchReportsInvalidateEarlierMatches(t *testing.T) {
	for _, operation := range []string{"all status", "discover"} {
		t.Run(operation, func(t *testing.T) {
			h := adoptionFixture(t)
			ctx := context.Background()
			if _, err := h.service.ApplyAdoption(ctx, h.plan(t, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c"})); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(h.team, "team", "agents.json")
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			records := metadataObject(before)
			records["zeta"] = []byte(`{"role":"engineer","runtime":"codex","sandbox":"worker-d","sandboxId":"id-d","githubApp":"example-zeta","repository":"example/product","slackBotUser":"U456"}`)
			data, err := json.Marshal(records)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			base := h.service.Runner
			mutated := false
			h.service.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
				out, err := base.Run(ctx, program, args, options)
				joined := strings.Join(args, " ")
				if !mutated && program == "sbx" && strings.Contains(joined, "factory-slack-verify") && strings.Contains(joined, "worker-d") {
					changed := strings.Replace(string(data), "example-gamma", "replacement-app", 1)
					if err := os.WriteFile(path, []byte(changed), 0600); err != nil {
						t.Fatal(err)
					}
					mutated = true
				}
				return out, err
			})
			found := 0
			if operation == "all status" {
				result, err := h.service.AgentStatus(ctx, h.team, "")
				if err != nil {
					t.Fatal(err)
				}
				for _, agent := range result.Agents {
					if agent.Name == "gamma" || agent.Name == "zeta" {
						found++
						if agent.Verified || agent.Status != "unavailable" {
							t.Fatalf("stale batch match: %+v", agent)
						}
					}
				}
			} else {
				result, err := h.service.Discover(ctx, h.team, "")
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range result.Rows {
					if row.Name == "gamma" || row.Name == "zeta" {
						found++
						if row.Status != "unavailable" {
							t.Fatalf("stale discovery match: %+v", row)
						}
					}
				}
			}
			if !mutated || found != 2 {
				t.Fatalf("mutation=%v, rows=%d", mutated, found)
			}
		})
	}
}
