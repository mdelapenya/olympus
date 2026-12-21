// Appended to the probe on explicit, authenticated reader requests only.
// Numeric row references stay scoped to the current workspace in every query.
function browse(kind, ref, page) {
  if (![ref, page].every((n) => Number.isSafeInteger(n) && n >= 0)) throw Error();
  const root = Buffer.from(process.cwd()).toString('hex');
  const scope = `WITH allowed AS (
    SELECT t.rowid AS ref,t.thread_id,t.title,t.updated_at
    FROM orchestration_v2_projection_threads t JOIN projection_projects p USING(project_id)
    WHERE p.workspace_root=CAST(X'${root}' AS TEXT) AND p.deleted_at IS NULL AND t.deleted_at IS NULL
  ) `;
  const select = (sql) => query(scope + sql);
  const list = (title, sql, links = []) => {
    const rows = select(sql + ' LIMIT 21 OFFSET ' + page * 20);
    return { title, links, rows: rows.slice(0, 20), more: rows.length > 20 };
  };
  if (kind === 'threads')
    return list(
      'Conversations',
      `SELECT ref,'thread' AS kind,title,updated_at AS stamp
    FROM allowed ORDER BY updated_at DESC,ref DESC`,
    );
  if (kind === 'children')
    return list(
      'Subagents',
      `SELECT a.rowid AS ref,'subagent' AS kind,
    COALESCE(json_extract(a.payload_json,'$.title'),'Subagent') AS title,a.status,a.updated_at AS stamp
    FROM allowed t JOIN orchestration_v2_projection_subagents a USING(thread_id)
    WHERE t.ref=${ref} ORDER BY a.updated_at DESC,a.rowid DESC`,
    );
  if (kind === 'subagent') {
    const [child] = select(`SELECT t.ref AS parent,c.ref AS child,a.status,a.updated_at AS stamp,
      json_extract(a.payload_json,'$.title') AS title,json_extract(a.payload_json,'$.prompt') AS prompt,
      json_extract(a.payload_json,'$.result') AS result FROM allowed t
      JOIN orchestration_v2_projection_subagents a USING(thread_id)
      LEFT JOIN allowed c ON c.thread_id=a.child_thread_id WHERE a.rowid=${ref}`);
    if (!child) throw Error();
    const links = [{ title: 'Parent conversation', kind: 'thread', ref: child.parent }];
    if (child.child) links.unshift({ title: 'Child transcript', kind: 'thread', ref: child.child });
    return {
      title: child.title || 'Subagent',
      links,
      rows: [
        { title: 'Assignment', text: child.prompt },
        { title: child.status, text: child.result, stamp: child.stamp },
      ],
    };
  }
  const sources = { session: 'provider_sessions', turn: 'provider_turns', tool: 'turn_items' };
  const source = sources[kind];
  const [thread] = select(
    kind === 'thread'
      ? 'SELECT ref,title FROM allowed WHERE ref=' + ref
      : `SELECT t.ref,t.title FROM allowed t JOIN orchestration_v2_projection_${source} s USING(thread_id) WHERE s.rowid=${ref}`,
  );
  if (!thread) throw Error();
  const links = [{ title: 'Subagents', kind: 'children', ref: thread.ref }];
  if (kind === 'turn' || kind === 'tool')
    links.unshift({ title: 'Full conversation', kind: 'thread', ref: thread.ref });
  const filter =
    kind === 'tool'
      ? ' AND i.rowid=' + ref
      : kind === 'turn'
        ? ' AND i.provider_turn_id=(SELECT provider_turn_id FROM orchestration_v2_projection_provider_turns WHERE rowid=' +
          ref +
          ')'
        : '';
  const toolDetail = kind === 'tool' ? 1 : 0;
  return list(
    thread.title || 'Conversation',
    `SELECT i.updated_at AS stamp,i.status,i.rowid AS ref,
    CASE WHEN ${toolDetail}=0 AND i.type NOT IN ('user_message','assistant_message') THEN 'tool' END AS kind,
    CASE i.type WHEN 'user_message' THEN 'User' WHEN 'assistant_message' THEN 'Assistant'
      ELSE COALESCE(json_extract(i.payload_json,'$.toolName'),replace(i.type,'_',' ')) END AS title,
    CASE WHEN i.type IN ('user_message','assistant_message') THEN json_extract(i.payload_json,'$.text')
      WHEN ${toolDetail}=1 THEN json_object('input',json_extract(i.payload_json,'$.input'),'output',json_extract(i.payload_json,'$.output'),
        'exitCode',json_extract(i.payload_json,'$.exitCode'),'steps',json_extract(i.payload_json,'$.steps')) END AS text
    FROM allowed t JOIN orchestration_v2_projection_turn_items i USING(thread_id)
    WHERE t.ref=${thread.ref} ${filter}
    AND i.type IN ('user_message','assistant_message','dynamic_tool','mcp_tool_call','command_execution','file_change','todo_list','web_search')
    AND (i.type<>'assistant_message' OR COALESCE(json_extract(i.payload_json,'$.phase'),'final_answer') IN ('commentary','final_answer'))
    ORDER BY i.ordinal DESC,i.rowid DESC`,
    links,
  );
}
try {
  console.log(JSON.stringify(browse(process.argv[3], Number(process.argv[4]), Number(process.argv[5]))));
} catch {
  process.exitCode = 1;
}
