package observatory

import (
	"context"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"

	_ "modernc.org/sqlite"
)

const recentActivitySQL = `WITH recent AS MATERIALIZED (
    SELECT t.thread_id FROM orchestration_v2_projection_threads t
    JOIN projection_projects p USING(project_id)
    WHERE p.workspace_root=?
      AND p.deleted_at IS NULL AND t.deleted_at IS NULL
    ORDER BY t.updated_at DESC LIMIT 8
  ), observations AS (
    SELECT i.type, i.status, i.updated_at AS stamp, NULL AS child, i.rowid AS ref,
      CASE WHEN i.type IN ('dynamic_tool','mcp_tool_call') THEN json_extract(i.payload_json,'$.toolName') END AS tool
    FROM orchestration_v2_projection_turn_items i WHERE i.rowid IN (
      SELECT j.rowid FROM recent t JOIN orchestration_v2_projection_turn_items j
        ON j.rowid IN (SELECT rowid FROM orchestration_v2_projection_turn_items
          WHERE thread_id=t.thread_id ORDER BY ordinal DESC LIMIT 16)
    )
    UNION ALL
    SELECT 'turn', p.status, COALESCE(p.completed_at,p.started_at), NULL,p.rowid,NULL
    FROM recent t JOIN orchestration_v2_projection_provider_turns p
      ON p.rowid IN (SELECT rowid FROM orchestration_v2_projection_provider_turns
        WHERE thread_id=t.thread_id ORDER BY started_at DESC, rowid DESC LIMIT 3)
    UNION ALL
    SELECT 'session', s.status, s.updated_at, NULL,s.rowid,NULL
    FROM recent t JOIN orchestration_v2_projection_provider_sessions s USING(thread_id)
    UNION ALL
    SELECT 'subagent', 'started', a.started_at, a.subagent_id,a.rowid,NULL
    FROM recent t JOIN orchestration_v2_projection_subagents a USING(thread_id)
    UNION ALL
    SELECT 'subagent', a.status, COALESCE(a.completed_at,a.updated_at), a.subagent_id,a.rowid,NULL
    FROM recent t JOIN orchestration_v2_projection_subagents a USING(thread_id)
    WHERE a.status NOT IN ('running','started')
  ), ranked AS (
  SELECT type,status,stamp,child,ref,tool,row_number() OVER (PARTITION BY type ORDER BY stamp DESC) AS position FROM observations
  WHERE type IN ('turn','command_execution','file_change','dynamic_tool','todo_list','web_search','session','subagent','mcp_tool_call')
    AND status IN ('completed','running','failed','waiting','cancelled','started','ready','stopped','interrupted','queued','starting')
    AND stamp >= ?
  ) SELECT type,status,stamp,child,ref,tool FROM ranked WHERE position<=12 ORDER BY stamp DESC`

var toolName = regexp.MustCompile(`^[a-zA-Z0-9._:/-]{1,160}$`)

func (p Probe) openT3() (*sql.DB, error) {
	path := p.DBPath
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, errProbe
		}
		path = filepath.Join(home, ".t3", "userdata", "statev2.sqlite")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, errProbe
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=query_only%281%29"}
	return sql.Open("sqlite", uri.String())
}

func (p Probe) recentActivity(ctx context.Context, workspace string) []Activity {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	db, err := p.openT3()
	if err != nil {
		return nil
	}
	defer db.Close()
	now := p.Now
	if now == nil {
		now = time.Now
	}
	cutoff := now().UTC().Add(-24 * time.Hour).Format("2006-01-02T15:04:05.000Z")
	rows, err := db.QueryContext(ctx, recentActivitySQL, workspace, cutoff)
	if err != nil {
		return nil
	}
	defer rows.Close()
	activity := []Activity{}
	for rows.Next() {
		var item Activity
		var stamp string
		var child sql.NullString
		var tool any
		if err := rows.Scan(&item.Type, &item.Status, &stamp, &child, &item.Ref, &tool); err != nil {
			return nil
		}
		timestamp, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			continue
		}
		item.At = timestamp.UnixMilli()
		if child.String != "" {
			item.Child = digestString(hex.EncodeToString([]byte(workspace)) + child.String)[:6]
		}
		if name, ok := tool.(string); ok && toolName.MatchString(name) {
			item.Tool = name
		}
		activity = append(activity, item)
	}
	if rows.Err() != nil {
		return nil
	}
	return activity
}
