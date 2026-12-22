package observatory

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestT3WALWorkspaceScope(t *testing.T) {
	workspace, err := canonicalWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "state #?.sqlite")
	uri := url.URL{Scheme: "file", Path: dbPath}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, query := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA wal_autocheckpoint=0",
		"CREATE TABLE projection_projects(project_id,workspace_root,deleted_at)",
		"CREATE TABLE orchestration_v2_projection_threads(thread_id,project_id,title,updated_at,deleted_at)",
		"CREATE TABLE orchestration_v2_projection_turn_items(thread_id, ordinal,type,status,updated_at,payload_json,provider_turn_id)",
		"CREATE TABLE orchestration_v2_projection_provider_turns(thread_id,status,completed_at,started_at,provider_turn_id)",
		"CREATE TABLE orchestration_v2_projection_provider_sessions(thread_id,status,updated_at)",
		"CREATE TABLE orchestration_v2_projection_subagents(thread_id,child_thread_id,subagent_id,status,started_at,completed_at,updated_at,payload_json)",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	stamp := "2026-12-20T12:00:00.123Z"
	for _, fixture := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO projection_projects VALUES (1,?,NULL),(2,?,NULL),(3,?,?)", []any{workspace, workspace + "/other", workspace, stamp}},
		{"INSERT INTO orchestration_v2_projection_threads VALUES ('a',1,'Private title',?,NULL),('b',2,'Foreign',?,NULL),('c',3,'Deleted',?,NULL)", []any{stamp, stamp, stamp}},
		{"INSERT INTO orchestration_v2_projection_turn_items VALUES ('a',1,'dynamic_tool','completed',?,?,'turn-a'),('b',1,'dynamic_tool','completed',?,?,'turn-b')", []any{stamp, `{"toolName":"safe-tool","input":"PRIVATE INPUT"}`, stamp, `{"toolName":"foreign"}`}},
		{"INSERT INTO orchestration_v2_projection_subagents VALUES ('a','b','secret-child','completed',?,?,?,?)", []any{stamp, stamp, stamp, `{"prompt":"assignment"}`}},
		{"INSERT INTO orchestration_v2_projection_threads VALUES ('d',1,'Nested conversation',?,NULL)", []any{stamp}},
		{"INSERT INTO orchestration_v2_projection_provider_turns VALUES ('a','completed',?,?,'turn-a'),('a','running',NULL,?,'turn-other'),('b','failed',?,?,'turn-b')", []any{stamp, stamp, stamp, stamp, stamp}},
		{"INSERT INTO orchestration_v2_projection_turn_items VALUES ('a',2,'dynamic_tool','running',?,?,'turn-other'),('d',1,'dynamic_tool','completed',?,?,'turn-child')", []any{stamp, `{"toolName":"other-turn-tool"}`, stamp, `{"toolName":"nested-tool"}`}},
	} {
		if _, err := db.Exec(fixture.sql, fixture.args...); err != nil {
			t.Fatal(err)
		}
	}
	p := Probe{DBPath: dbPath, Now: func() time.Time { return time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC) }}
	ctx := context.Background()
	activity := p.recentActivity(ctx, workspace)
	encoded, _ := json.Marshal(activity)
	var subagents []Activity
	for _, item := range activity {
		if item.Type == "subagent" {
			subagents = append(subagents, item)
		}
	}
	if len(subagents) != 2 || !runtimeChild.MatchString(subagents[0].Child) || subagents[0].Child != subagents[1].Child || subagents[0].Status == subagents[1].Status {
		t.Fatalf("unexpected paired subagent metadata: %+v", subagents)
	}
	if len(activity) != 7 || !strings.Contains(string(encoded), "safe-tool") || strings.Contains(string(encoded), "PRIVATE") || strings.Contains(string(encoded), "secret-child") || strings.Contains(string(encoded), "foreign") {
		t.Fatalf("unexpected metadata %s", encoded)
	}
	for _, kind := range []string{"thread", "tool"} {
		if _, err := p.Read(ctx, workspace, kind, 2, 0); err == nil {
			t.Fatalf("allowed foreign %s", kind)
		}
	}
	details, err := p.Read(ctx, workspace, "subagent", 1, 0)
	if err != nil || !strings.Contains(string(details), "assignment") || strings.Contains(string(details), "Child transcript") || !strings.Contains(string(details), `"text":null`) {
		t.Fatalf("unexpected subagent %s, %v", details, err)
	}
	details, err = p.Read(ctx, workspace, "tool", 1, 0)
	if err != nil || !strings.Contains(string(details), "PRIVATE INPUT") {
		t.Fatalf("unexpected tool detail %s, %v", details, err)
	}
	details, err = p.Read(ctx, workspace, "threads", 0, maxSafe)
	if err != nil || !strings.Contains(string(details), `"rows":[],"more":false`) {
		t.Fatalf("unexpected empty page %s, %v", details, err)
	}
	var turns []Activity
	for _, item := range activity {
		if item.Type == "turn" {
			turns = append(turns, item)
		}
	}
	if len(turns) != 2 || turns[0].At != turns[1].At || turns[0].Ref == turns[1].Ref || turns[0].Status == turns[1].Status {
		t.Fatalf("unexpected same-timestamp provider turns: %+v", turns)
	}
	for i, tool := range []string{"safe-tool", "other-turn-tool"} {
		page, err := p.Read(ctx, workspace, "turn", int64(i+1), 0)
		if err != nil || !strings.Contains(string(page), tool) || strings.Contains(string(page), []string{"other-turn-tool", "safe-tool"}[i]) {
			t.Fatalf("provider turn %d has unexpected rows: %s, %v", i+1, page, err)
		}
	}
	if _, err := db.Exec("UPDATE orchestration_v2_projection_subagents SET child_thread_id='d', payload_json=? WHERE rowid=1", `{"prompt":"assignment","result":"verification"}`); err != nil {
		t.Fatal(err)
	}
	details, err = p.Read(ctx, workspace, "subagent", 1, 0)
	var childPage readerPage
	if err != nil || json.Unmarshal(details, &childPage) != nil || len(childPage.Links) != 2 || childPage.Links[0].Title != "Child transcript" || !strings.Contains(string(details), "verification") {
		t.Fatalf("unexpected nested subagent response: %s, %v", details, err)
	}
	child := childPage.Links[0]
	details, err = p.Read(ctx, workspace, child.Kind, child.Ref, 0)
	if err != nil || !strings.Contains(string(details), "Nested conversation") || !strings.Contains(string(details), "nested-tool") {
		t.Fatalf("unexpected child transcript: %s, %v", details, err)
	}
	if activity = p.recentActivity(ctx, workspace+"/unknown"); activity == nil || len(activity) != 0 {
		t.Fatalf("expected nonnil empty activity, got %v", activity)
	}
	p.DBPath = filepath.Join(t.TempDir(), "missing.sqlite")
	if activity = p.recentActivity(ctx, workspace); activity != nil {
		t.Fatalf("expected unavailable activity, got %v", activity)
	}
}
