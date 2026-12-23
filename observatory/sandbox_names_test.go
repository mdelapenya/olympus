package observatory

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSandboxNamesInventoryMappingAndTransport(t *testing.T) {
	for _, name := range []string{"worker.c", "Worker-C", "7-worker", "worker--c", "worker.", strings.Repeat("w", 64)} {
		t.Run(name, func(t *testing.T) {
			c, mapping := joinedFixture(t)
			raw, _ := json.Marshal(map[string]any{"gamma": map[string]string{"sandbox": name, "sandboxId": "id-c"}})
			if err := os.WriteFile(filepath.Join(c.Root, "team", "agents.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
			putMapping(t, mapping, string(raw))
			roster, err := c.roster()
			if err != nil || len(roster) != 1 || roster[0].Sandbox != name {
				t.Fatalf("roster: %+v %v", roster, err)
			}
			boxesRaw, _ := json.Marshal([]Box{{Name: name, ID: "id-c", Status: "running"}, {Name: "unrelated.box", ID: "other-id", Status: "running"}})
			c.Run = func(context.Context, string, string, []string, io.Reader, int64) ([]byte, error) {
				return boxesRaw, nil
			}
			boxes, err := c.boxes(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if status := boundStatus(roster[0], boxes); status != "Connected" {
				t.Fatal(status)
			}
			boxes[0].ID = "replacement"
			if status := boundStatus(roster[0], boxes); status != "Identity changed" {
				t.Fatal(status)
			}
		})
	}
}

func TestSandboxNamesRejectUnsafeTargetsAndRetainHandleIDChecks(t *testing.T) {
	for _, field := range []string{"sandbox", "sandboxId", "handle"} {
		for _, name := range []string{"", "default", "a", ".worker", "-worker", "worker_name", "worker+name", "../worker", "worker/other", "worker name", "worker\nname", "worker;id", "$(id)"} {
			if field != "sandbox" && (name == "default" || name == "a" || name == "worker_name") {
				continue
			}
			row := map[string]string{"sandbox": "worker-c", "sandboxId": "id-c"}
			handle := "gamma"
			if field == "handle" {
				handle = name
			} else {
				row[field] = name
			}
			raw, _ := json.Marshal(map[string]any{handle: row})
			if _, err := Inventory(raw, false); err == nil {
				t.Errorf("accepted %s %q", field, name)
			}
		}
	}
	raw := []byte(`{"gamma":{"sandbox":"worker-c","sandboxId":"id.c"}}`)
	if _, err := Inventory(raw, false); err == nil {
		t.Fatal("sandbox name grammar broadened IDs")
	}
	if _, err := mappingRows([]byte(`{"worker.c":{}}`)); err == nil {
		t.Fatal("sandbox grammar broadened mapping handles")
	}
}
