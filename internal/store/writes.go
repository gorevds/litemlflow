package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/gorevds/litemlflow/internal/model"
)

// Run-scoped writes: metrics, params, tags. Every exported method runs one
// transaction that starts with lockRun, so existence checks and the
// before-values recorded for time-travel are read under the write lock.

const (
	parentRunTag = "mlflow.parentRunId"
	runNameTag   = "mlflow.runName"
)

// RunBatch is the payload of one atomic log-batch call.
type RunBatch struct {
	Metrics []model.Metric
	Params  []model.Param
	Tags    []model.KV
}

// CreateRun inserts a new run. The caller is expected to provide an ID
// (typically via model.NewRunID).
func (s *SQLiteStore) CreateRun(ctx context.Context, r *model.Run) error {
	return s.CreateRunWithTags(ctx, r, nil)
}

// CreateRunWithTags inserts a run together with its initial tags, all or
// nothing.
func (s *SQLiteStore) CreateRunWithTags(ctx context.Context, r *model.Run, tags []model.KV) error {
	if r.ID == "" {
		r.ID = model.NewRunID()
	}
	if r.Status == "" {
		r.Status = model.StatusRunning
	}
	if r.Kind == "" {
		r.Kind = model.KindClassic
	}
	if r.LifecycleStage == "" {
		r.LifecycleStage = model.LifecycleActive
	}
	if r.StartTime == 0 {
		r.StartTime = time.Now().UnixMilli()
	}
	if r.ArtifactURI == "" {
		// Use the proxy URI scheme that the MLflow client recognizes for
		// HTTP-routed artifact transfer. The actual filesystem mapping is
		// handled by the artifact router (which uses run_id as scope), so
		// the URI path only needs to contain the run ID.
		r.ArtifactURI = "mlflow-artifacts:/" + r.ID
	}
	rest := make([]model.KV, 0, len(tags))
	for _, t := range tags {
		if t.Key == parentRunTag && t.Value != "" {
			r.ParentRunID = t.Value // setParentRunID mirrors it back as a tag
			continue
		}
		if t.Key == runNameTag && r.Name == "" {
			r.Name = t.Value
		}
		rest = append(rest, t)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	mapErr := func(err error) error {
		if isUniqueViolation(err) {
			return ErrAlreadyExists
		}
		if isFKViolation(err) {
			return ErrNotFound
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO runs(id, experiment_id, name, status, start_time, end_time, artifact_uri, lifecycle_stage, user_id, source_type, source_name, run_kind)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.ExperimentID, nilIfEmpty(r.Name), r.Status, r.StartTime, r.EndTime, r.ArtifactURI, r.LifecycleStage,
		nilIfEmpty(r.UserID), nilIfEmpty(r.SourceType), nilIfEmpty(r.SourceName), r.Kind); err != nil {
		return mapErr(err)
	}
	if err := setParentRunID(ctx, tx, r.ID, r.ParentRunID); err != nil {
		return mapErr(err)
	}
	for _, t := range rest {
		if err := upsertTag(ctx, tx, r.ID, t); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LogBatch writes metrics, params and tags atomically: an invalid entry
// anywhere in the batch leaves the run untouched, so the client can fix and
// resend the whole batch.
func (s *SQLiteStore) LogBatch(ctx context.Context, runID string, b RunBatch) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockRun(ctx, tx, runID); err != nil {
		return err
	}
	if err := insertMetrics(ctx, tx, runID, b.Metrics); err != nil {
		return err
	}
	for _, p := range b.Params {
		if err := insertParam(ctx, tx, runID, p); err != nil {
			return err
		}
	}
	for _, t := range b.Tags {
		if err := setTagTx(ctx, tx, runID, t); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LogMetrics inserts multiple metrics in a single transaction.
// Duplicate (run_id, key, timestamp, step) tuples are silently ignored
// to keep idempotent retries safe.
func (s *SQLiteStore) LogMetrics(ctx context.Context, runID string, ms []model.Metric) error {
	if len(ms) == 0 {
		return nil
	}
	return s.LogBatch(ctx, runID, RunBatch{Metrics: ms})
}

// LogParam writes an immutable parameter. Returns ErrAlreadyExists if a
// different value is already set under the same key.
func (s *SQLiteStore) LogParam(ctx context.Context, runID string, p model.Param) error {
	return s.LogBatch(ctx, runID, RunBatch{Params: []model.Param{p}})
}

// LogParams writes multiple params atomically.
func (s *SQLiteStore) LogParams(ctx context.Context, runID string, ps []model.Param) error {
	if len(ps) == 0 {
		return nil
	}
	return s.LogBatch(ctx, runID, RunBatch{Params: ps})
}

// SetTag upserts a tag. mlflow.parentRunId and mlflow.runName also update the
// structural columns they mirror.
func (s *SQLiteStore) SetTag(ctx context.Context, runID string, t model.KV) error {
	return s.LogBatch(ctx, runID, RunBatch{Tags: []model.KV{t}})
}

// SetTags upserts multiple tags atomically.
func (s *SQLiteStore) SetTags(ctx context.Context, runID string, ts []model.KV) error {
	return s.LogBatch(ctx, runID, RunBatch{Tags: ts})
}

// lockRun takes SQLite's write lock with a no-op update of the run row and
// reports ErrNotFound when the run is missing. Starting a transaction with a
// write avoids the read→write upgrade that fails with SQLITE_BUSY_SNAPSHOT
// under concurrent writers.
func lockRun(ctx context.Context, tx dbtx, runID string) error {
	res, err := tx.ExecContext(ctx, `UPDATE runs SET start_time = start_time WHERE id = ?`, runID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func insertMetrics(ctx context.Context, tx *sql.Tx, runID string, ms []model.Metric) error {
	if len(ms) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO metrics(run_id, key, value, timestamp, step) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(run_id, key, timestamp, step) DO NOTHING
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := time.Now().UnixMilli()
	for _, m := range ms {
		if err := invalidValue(model.ValidKey(m.Key)); err != nil {
			return err
		}
		// Reject non-finite values: the JSON response layer cannot encode
		// NaN/Inf, so storing them yields unreadable runs (independent-review
		// 2.5). MLflow clients that truly need to record divergence should log
		// a sentinel finite value or a tag instead.
		if math.IsNaN(m.Value) || math.IsInf(m.Value, 0) {
			return fmt.Errorf("%w: metric %q value must be finite", ErrInvalidValue, m.Key)
		}
		if m.Timestamp == 0 {
			m.Timestamp = now
		}
		if _, err := stmt.ExecContext(ctx, runID, m.Key, m.Value, m.Timestamp, m.Step); err != nil {
			return err
		}
	}
	return nil
}

func insertParam(ctx context.Context, tx dbtx, runID string, p model.Param) error {
	if err := invalidValue(model.ValidKey(p.Key)); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO params(run_id, key, value) VALUES (?, ?, ?)
		ON CONFLICT(run_id, key) DO NOTHING`, runID, p.Key, p.Value)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	var existing string
	if err := tx.QueryRowContext(ctx,
		`SELECT value FROM params WHERE run_id = ? AND key = ?`, runID, p.Key).Scan(&existing); err != nil {
		return err
	}
	if existing != p.Value {
		return fmt.Errorf("%w: param %q is already logged with a different value", ErrAlreadyExists, p.Key)
	}
	return nil // idempotent re-set
}

// upsertTag writes one tag plus its time-travel event.
func upsertTag(ctx context.Context, tx dbtx, runID string, t model.KV) error {
	if err := invalidValue(model.ValidKey(t.Key)); err != nil {
		return err
	}
	payload := map[string]any{"key": t.Key, "value": t.Value}
	if before, ok := readTagValue(ctx, tx, runID, t.Key); ok {
		payload["before"] = before
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tags(run_id, key, value) VALUES (?, ?, ?)
		ON CONFLICT(run_id, key) DO UPDATE SET value = excluded.value
	`, runID, t.Key, t.Value); err != nil {
		return err
	}
	return writeRunEvent(ctx, tx, EventTagSet, runID, payload)
}

// setTagTx is upsertTag plus the structural columns mirrored by MLflow's
// system tags.
func setTagTx(ctx context.Context, tx dbtx, runID string, t model.KV) error {
	if err := upsertTag(ctx, tx, runID, t); err != nil {
		return err
	}
	if t.Value == "" {
		return nil
	}
	switch t.Key {
	case parentRunTag:
		if err := syncParentRunIDFromTag(ctx, tx, runID, t.Value); err != nil {
			if isFKViolation(err) {
				return fmt.Errorf("%w: parent run %q", ErrNotFound, t.Value)
			}
			return err
		}
	case runNameTag:
		before := captureRunBefore(ctx, tx, runID)
		if before == nil {
			return errors.New("read run state for event log")
		}
		if before["name"] == t.Value {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE runs SET name = ? WHERE id = ?`, t.Value, runID); err != nil {
			return err
		}
		return writeRunEvent(ctx, tx, EventRunUpdate, runID, map[string]any{"before": before})
	}
	return nil
}
