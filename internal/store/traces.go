package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/gorevds/litemlflow/internal/model"
)

// InsertSpans bulk-inserts trace spans atomically. A span linked to a run
// belongs to that run's workspace; otherwise Span.WorkspaceID ("" = default)
// is its owner. Spans may arrive before their parent.
func (s *SQLiteStore) InsertSpans(ctx context.Context, spans []model.Span) error {
	if len(spans) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO traces(id, trace_id, parent_id, run_id, workspace_id, name, span_kind, start_time, end_time,
		                   attributes_json, events_json, status_code, status_message)
		VALUES (?1, ?2, ?3, ?4,
		        COALESCE((SELECT e.workspace_id FROM runs r JOIN experiments e ON e.id = r.experiment_id WHERE r.id = ?4), ?5),
		        ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13)
		ON CONFLICT(id) DO UPDATE SET
		  run_id = COALESCE(traces.run_id, excluded.run_id),
		  end_time = excluded.end_time,
		  attributes_json = excluded.attributes_json,
		  events_json = excluded.events_json,
		  status_code = excluded.status_code,
		  status_message = excluded.status_message
		WHERE traces.trace_id = excluded.trace_id
		  AND traces.workspace_id = excluded.workspace_id
		  AND (traces.run_id IS excluded.run_id OR traces.run_id IS NULL)
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, sp := range spans {
		if sp.ID == "" {
			sp.ID = model.NewSpanID()
		}
		if sp.TraceID == "" {
			sp.TraceID = sp.ID
		}
		if sp.WorkspaceID == "" {
			sp.WorkspaceID = "default"
		}
		res, err := stmt.ExecContext(ctx, sp.ID, sp.TraceID, nilIfEmpty(sp.ParentID), nilIfEmpty(sp.RunID), sp.WorkspaceID,
			sp.Name, nilIfEmpty(sp.Kind), sp.StartTimeNS, sp.EndTimeNS,
			nilIfEmpty(sp.AttributesJSON), nilIfEmpty(sp.EventsJSON),
			nilIfEmpty(sp.StatusCode), nilIfEmpty(sp.StatusMessage))
		if err != nil {
			if isFKViolation(err) {
				return fmt.Errorf("%w: run %q of span %q", ErrNotFound, sp.RunID, sp.ID)
			}
			return err
		}
		// The upsert only updates a span that belongs to the same trace and
		// run; a colliding span id from another trace/run (possibly another
		// workspace) would otherwise overwrite that span's data.
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: span %q already exists in a different trace or run", ErrConflict, sp.ID)
		}
	}
	return tx.Commit()
}

// GetSpansByRun returns all spans associated with a run, ordered by start time.
func (s *SQLiteStore) GetSpansByRun(ctx context.Context, runID string) ([]model.Span, error) {
	return s.querySpans(ctx, `WHERE run_id = ? ORDER BY start_time ASC`, runID)
}

// GetSpansByTrace returns the spans of one trace visible in a workspace.
func (s *SQLiteStore) GetSpansByTrace(ctx context.Context, workspaceID, traceID string) ([]model.Span, error) {
	if workspaceID == "" {
		workspaceID = "default"
	}
	return s.querySpans(ctx, `WHERE trace_id = ? AND workspace_id = ? ORDER BY start_time ASC`, traceID, workspaceID)
}

func (s *SQLiteStore) querySpans(ctx context.Context, where string, args ...any) ([]model.Span, error) {
	q := `SELECT id, trace_id, COALESCE(parent_id,''), COALESCE(run_id,''), workspace_id, name, COALESCE(span_kind,''),
	             start_time, end_time, COALESCE(attributes_json,''), COALESCE(events_json,''),
	             COALESCE(status_code,''), COALESCE(status_message,'')
	      FROM traces ` + where
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Span
	for rows.Next() {
		var sp model.Span
		var endTime sql.NullInt64
		if err := rows.Scan(&sp.ID, &sp.TraceID, &sp.ParentID, &sp.RunID, &sp.WorkspaceID, &sp.Name, &sp.Kind,
			&sp.StartTimeNS, &endTime, &sp.AttributesJSON, &sp.EventsJSON, &sp.StatusCode, &sp.StatusMessage); err != nil {
			return nil, err
		}
		if endTime.Valid {
			v := endTime.Int64
			sp.EndTimeNS = &v
		}
		out = append(out, sp)
	}
	return out, rows.Err()
}

// TraceListOptions controls ListTraces.
type TraceListOptions struct {
	WorkspaceID string
	Query       string // substring of any span name, or a trace ID prefix
	ErrorsOnly  bool
	MaxResults  int // default 50, max 500
	PageToken   string
}

// TraceSummary is one row of the traces list.
type TraceSummary struct {
	TraceID     string `json:"trace_id"`
	Name        string `json:"name"` // name of the root (or earliest) span
	RunID       string `json:"run_id,omitempty"`
	StartTimeNS int64  `json:"start_time_ns"`
	EndTimeNS   *int64 `json:"end_time_ns,omitempty"`
	SpanCount   int64  `json:"span_count"`
	ErrorCount  int64  `json:"error_count"`
}

// ListTraces returns one summary per trace in a workspace, most recent first.
func (s *SQLiteStore) ListTraces(ctx context.Context, opt TraceListOptions) (SearchResult[*TraceSummary], error) {
	var none SearchResult[*TraceSummary]
	if opt.WorkspaceID == "" {
		opt.WorkspaceID = "default"
	}
	if opt.MaxResults <= 0 {
		opt.MaxResults = 50
	}
	if opt.MaxResults > 500 {
		opt.MaxResults = 500
	}
	inner := `
		SELECT trace_id, MIN(start_time) AS started, MAX(end_time) AS ended, COUNT(*) AS n,
		       SUM(CASE WHEN status_code = 'ERROR' THEN 1 ELSE 0 END) AS errors,
		       COALESCE(MAX(run_id), '') AS run_id
		FROM traces WHERE workspace_id = ?`
	args := []any{opt.WorkspaceID}
	if opt.Query != "" {
		inner += ` AND trace_id IN (SELECT trace_id FROM traces WHERE workspace_id = ? AND (name LIKE ? ESCAPE '\' OR trace_id LIKE ? ESCAPE '\'))`
		q := escapeLike(opt.Query)
		args = append(args, opt.WorkspaceID, "%"+q+"%", q+"%")
	}
	inner += ` GROUP BY trace_id`
	where := " WHERE 1=1"
	if opt.ErrorsOnly {
		where += " AND errors > 0"
	}
	kcols := []keysetCol{{expr: "started", desc: true}, {expr: "trace_id"}}
	if opt.PageToken != "" {
		cur, err := decodeCursor(opt.PageToken, len(kcols))
		if err != nil {
			return none, err
		}
		pred, pargs := keysetPredicate(kcols, cur)
		where += " AND " + pred
		args = append(args, pargs...)
	}
	// The display name is the root span's; a trace whose root has not arrived
	// yet is named after its earliest span.
	q := `SELECT trace_id, started, ended, n, errors, run_id,
	             (SELECT name FROM traces r WHERE r.trace_id = g.trace_id AND r.workspace_id = ?
	              ORDER BY (r.parent_id IS NOT NULL), r.start_time LIMIT 1)
	      FROM (` + inner + `) g` + where + ` ORDER BY ` + keysetOrderClause(kcols) + ` LIMIT ?`
	args = append([]any{opt.WorkspaceID}, args...)
	args = append(args, opt.MaxResults+1)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return none, err
	}
	defer rows.Close()
	var out []*TraceSummary
	for rows.Next() {
		var t TraceSummary
		var end sql.NullInt64
		if err := rows.Scan(&t.TraceID, &t.StartTimeNS, &end, &t.SpanCount, &t.ErrorCount, &t.RunID, &t.Name); err != nil {
			return none, err
		}
		if end.Valid {
			t.EndTimeNS = &end.Int64
		}
		out = append(out, &t)
	}
	if err := rows.Err(); err != nil {
		return none, err
	}
	var token string
	if len(out) > opt.MaxResults {
		out = out[:opt.MaxResults]
		last := out[len(out)-1]
		kcols[0].val, kcols[1].val = last.StartTimeNS, last.TraceID
		token = encodeCursor(kcols)
	}
	return SearchResult[*TraceSummary]{Items: out, NextPageToken: token}, nil
}
