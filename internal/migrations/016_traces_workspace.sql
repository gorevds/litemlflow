-- 016_traces_workspace: make OTLP traces first-class.
--
-- 1. Drop the self-referencing FK on traces.parent_id. OpenTelemetry exporters
--    send a span when it ENDS, so children arrive before their parent (often in
--    a different batch), and a parent recorded by another service may never
--    arrive at all. With the FK every such export was rejected.
-- 2. Add workspace_id. Spans without a run_id had no owner, so they could not
--    be listed without leaking across workspaces. Spans linked to a run inherit
--    that run's workspace; the rest go to 'default', the only workspace an
--    ingest without X-Workspace could have targeted.

-- UP

CREATE TABLE traces_v2 (
    id              TEXT PRIMARY KEY,
    trace_id        TEXT NOT NULL,
    parent_id       TEXT,
    run_id          TEXT,
    workspace_id    TEXT NOT NULL DEFAULT 'default'
        REFERENCES workspaces(id) ON DELETE CASCADE,
    name            TEXT NOT NULL,
    span_kind       TEXT,
    start_time      INTEGER NOT NULL,
    end_time        INTEGER,
    attributes_json TEXT,
    events_json     TEXT,
    status_code     TEXT,
    status_message  TEXT,
    FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE
);
INSERT INTO traces_v2(id, trace_id, parent_id, run_id, workspace_id, name, span_kind, start_time, end_time,
                      attributes_json, events_json, status_code, status_message)
SELECT t.id, t.trace_id, t.parent_id, t.run_id, COALESCE(e.workspace_id, 'default'), t.name, t.span_kind,
       t.start_time, t.end_time, t.attributes_json, t.events_json, t.status_code, t.status_message
FROM traces t
LEFT JOIN runs r ON r.id = t.run_id
LEFT JOIN experiments e ON e.id = r.experiment_id;
DROP TABLE traces;
ALTER TABLE traces_v2 RENAME TO traces;

CREATE INDEX idx_traces_run ON traces(run_id);
CREATE INDEX idx_traces_trace ON traces(trace_id);
CREATE INDEX idx_traces_ws_start ON traces(workspace_id, start_time);

-- DOWN
--
-- The restored parent_id FK cannot hold references to spans that were never
-- received; those spans become roots.

CREATE TABLE traces_orig (
    id              TEXT PRIMARY KEY,
    trace_id        TEXT NOT NULL,
    parent_id       TEXT,
    run_id          TEXT,
    name            TEXT NOT NULL,
    span_kind       TEXT,
    start_time      INTEGER NOT NULL,
    end_time        INTEGER,
    attributes_json TEXT,
    events_json     TEXT,
    status_code     TEXT,
    status_message  TEXT,
    FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE,
    FOREIGN KEY (parent_id) REFERENCES traces_orig(id) ON DELETE CASCADE
);
INSERT INTO traces_orig(id, trace_id, parent_id, run_id, name, span_kind, start_time, end_time,
                        attributes_json, events_json, status_code, status_message)
SELECT t.id, t.trace_id,
       CASE WHEN EXISTS (SELECT 1 FROM traces p WHERE p.id = t.parent_id) THEN t.parent_id END,
       t.run_id, t.name, t.span_kind, t.start_time, t.end_time,
       t.attributes_json, t.events_json, t.status_code, t.status_message
FROM traces t;
DROP TABLE traces;
ALTER TABLE traces_orig RENAME TO traces;

CREATE INDEX idx_traces_run ON traces(run_id);
CREATE INDEX idx_traces_parent ON traces(parent_id);
CREATE INDEX idx_traces_trace ON traces(trace_id);
