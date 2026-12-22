package observatory

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

const readerScope = `WITH allowed AS (
    SELECT t.rowid AS ref,t.thread_id,t.title,t.updated_at
    FROM orchestration_v2_projection_threads t JOIN projection_projects p USING(project_id)
    WHERE p.workspace_root=? AND p.deleted_at IS NULL AND t.deleted_at IS NULL
  ) `
const threadsSQL = `SELECT ref,'thread' AS kind,title,updated_at AS stamp
    FROM allowed ORDER BY updated_at DESC,ref DESC`
const childrenSQL = `SELECT a.rowid AS ref,'subagent' AS kind,
    COALESCE(json_extract(a.payload_json,'$.title'),'Subagent') AS title,a.status,a.updated_at AS stamp
    FROM allowed t JOIN orchestration_v2_projection_subagents a USING(thread_id)
    WHERE t.ref=? ORDER BY a.updated_at DESC,a.rowid DESC`
const subagentSQL = `SELECT t.ref AS parent,c.ref AS child,a.status,a.updated_at AS stamp,
      json_extract(a.payload_json,'$.title') AS title,json_extract(a.payload_json,'$.prompt') AS prompt,
      json_extract(a.payload_json,'$.result') AS result FROM allowed t
      JOIN orchestration_v2_projection_subagents a USING(thread_id)
      LEFT JOIN allowed c ON c.thread_id=a.child_thread_id WHERE a.rowid=?`
const conversationSQL = `SELECT i.updated_at AS stamp,i.status,i.rowid AS ref,
    CASE WHEN ?=0 AND i.type NOT IN ('user_message','assistant_message') THEN 'tool' END AS kind,
    CASE i.type WHEN 'user_message' THEN 'User' WHEN 'assistant_message' THEN 'Assistant'
      ELSE COALESCE(json_extract(i.payload_json,'$.toolName'),replace(i.type,'_',' ')) END AS title,
    CASE WHEN i.type IN ('user_message','assistant_message') THEN json_extract(i.payload_json,'$.text')
      WHEN ?=1 THEN json_object('input',json_extract(i.payload_json,'$.input'),'output',json_extract(i.payload_json,'$.output'),
        'exitCode',json_extract(i.payload_json,'$.exitCode'),'steps',json_extract(i.payload_json,'$.steps')) END AS text
    FROM allowed t JOIN orchestration_v2_projection_turn_items i USING(thread_id)
    WHERE t.ref=? %FILTER%
    AND i.type IN ('user_message','assistant_message','dynamic_tool','mcp_tool_call','command_execution','file_change','todo_list','web_search')
    AND (i.type<>'assistant_message' OR COALESCE(json_extract(i.payload_json,'$.phase'),'final_answer') IN ('commentary','final_answer'))
    ORDER BY i.ordinal DESC,i.rowid DESC`

const maxSafe = 1<<53 - 1
const readLimit = 8 << 20

type readerLink struct {
	Title string `json:"title"`
	Kind  string `json:"kind"`
	Ref   int64  `json:"ref"`
}

type readerPage struct {
	Title any               `json:"title"`
	Links []readerLink      `json:"links"`
	Rows  []json.RawMessage `json:"rows"`
	More  *bool             `json:"more,omitempty"`
}

func readerRows(ctx context.Context, tx *sql.Tx, query string, args []any) ([]json.RawMessage, bool, error) {
	rows, err := tx.QueryContext(ctx, readerScope+query, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, false, err
	}
	values := make([]any, len(columns))
	dest := make([]any, len(columns))
	for i := range dest {
		dest[i] = &values[i]
	}
	result := []json.RawMessage{}
	size := 0
	more := false
	for rows.Next() {
		if len(result) == 20 {
			more = true
			break
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, false, err
		}
		row := make(map[string]any, len(values))
		for i, key := range columns {
			row[key] = values[i]
		}
		encoded, err := json.Marshal(row)
		size += len(encoded)
		if err != nil || size > readLimit {
			return nil, false, errProbe
		}
		result = append(result, encoded)
	}
	return result, more, rows.Err()
}

func readerTitle(value any, fallback string) any {
	switch value {
	case nil, "", int64(0), float64(0), false:
		return fallback
	}
	return value
}

func (p Probe) Read(ctx context.Context, workspace, kind string, ref, page int64) (json.RawMessage, error) {
	if ref < 0 || ref > maxSafe || page < 0 || page > maxSafe {
		return nil, errProbe
	}
	switch kind {
	case "threads", "children", "subagent", "thread", "session", "turn", "tool":
	default:
		return nil, errProbe
	}
	root, err := canonicalWorkspace(workspace)
	if err != nil {
		return nil, errProbe
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	db, err := p.openT3()
	if err != nil {
		return nil, errProbe
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, errProbe
	}
	defer tx.Rollback()
	result, err := readPage(ctx, tx, root, kind, ref, page)
	if err != nil {
		return nil, errProbe
	}
	if len(result) > readLimit || ctx.Err() != nil {
		return nil, errProbe
	}
	return result, nil
}

func readPage(ctx context.Context, tx *sql.Tx, root, kind string, ref, page int64) ([]byte, error) {
	links := []readerLink{}
	list := func(title any, query string, args ...any) ([]byte, error) {
		rows := []json.RawMessage{}
		more := false
		if page <= maxSafe/20 {
			params := append([]any{root}, args...)
			var err error
			rows, more, err = readerRows(ctx, tx, query+" LIMIT 21 OFFSET ?", append(params, page*20))
			if err != nil {
				return nil, err
			}
		}
		return json.Marshal(readerPage{title, links, rows, &more})
	}
	switch kind {
	case "threads":
		return list("Conversations", threadsSQL)
	case "children":
		return list("Subagents", childrenSQL, ref)
	case "subagent":
		var parent int64
		var child sql.NullInt64
		var status, stamp, title, prompt, result any
		err := tx.QueryRowContext(ctx, readerScope+subagentSQL, root, ref).Scan(&parent, &child, &status, &stamp, &title, &prompt, &result)
		if err != nil {
			return nil, err
		}
		if child.Valid && child.Int64 != 0 {
			links = append(links, readerLink{"Child transcript", "thread", child.Int64})
		}
		links = append(links, readerLink{"Parent conversation", "thread", parent})
		rows := []map[string]any{{"title": "Assignment", "text": prompt}, {"title": status, "text": result, "stamp": stamp}}
		return json.Marshal(struct {
			Title any              `json:"title"`
			Links []readerLink     `json:"links"`
			Rows  []map[string]any `json:"rows"`
		}{readerTitle(title, "Subagent"), links, rows})
	}
	query := "SELECT ref,title FROM allowed WHERE ref=?"
	sources := map[string]string{"session": "provider_sessions", "turn": "provider_turns", "tool": "turn_items"}
	if source := sources[kind]; source != "" {
		query = "SELECT t.ref,t.title FROM allowed t JOIN orchestration_v2_projection_" + source + " s USING(thread_id) WHERE s.rowid=?"
	}
	var thread int64
	var title any
	if err := tx.QueryRowContext(ctx, readerScope+query, root, ref).Scan(&thread, &title); err != nil {
		return nil, err
	}
	if kind == "turn" || kind == "tool" {
		links = append(links, readerLink{"Full conversation", "thread", thread})
	}
	links = append(links, readerLink{"Subagents", "children", thread})
	toolDetail := 0
	filter := ""
	args := []any{toolDetail, toolDetail, thread}
	switch kind {
	case "tool":
		filter = "AND i.rowid=?"
		args = []any{1, 1, thread, ref}
	case "turn":
		filter = "AND i.provider_turn_id=(SELECT provider_turn_id FROM orchestration_v2_projection_provider_turns WHERE rowid=?)"
		args = append(args, ref)
	}
	return list(readerTitle(title, "Conversation"), strings.Replace(conversationSQL, "%FILTER%", filter, 1), args...)
}
