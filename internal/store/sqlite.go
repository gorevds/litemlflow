package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gorevds/litemlflow/internal/migrations"
	"github.com/gorevds/litemlflow/internal/model"

	_ "modernc.org/sqlite"
)

// SQLiteStore is the canonical Store backed by SQLite via modernc.org/sqlite.
type SQLiteStore struct {
	db   *sql.DB
	root string
}

// OpenSQLite opens (or creates) a SQLite database at path and prepares the
// connection for safe concurrent use.
//
// path is the database file. root is the data directory used for artifact
// path resolution.
func OpenSQLite(ctx context.Context, path, root string) (*SQLiteStore, error) {
	if path == "" {
		return nil, errors.New("database path is required")
	}
	// Pragmas:
	//   _journal=WAL: WAL is mandatory for concurrent readers + single writer.
	//   _synchronous=NORMAL: durable across power loss for *committed* WAL frames.
	//   _busy_timeout=5000: wait up to 5s for write lock (default is 0 = fail fast).
	//   _foreign_keys=on: enforce FKs at runtime.
	//
	// Performance pragmas (added in T2.6 per the storage-architect review —
	// see docs/reports/2026-05-08-deep-review.md):
	//   _cache_size=-65536: 64 MiB page cache (default 2 MiB; negative means
	//     KiB rather than pages, so this is portable across page sizes).
	//   _temp_store=MEMORY: keep temp B-trees and sort buffers in RAM. Big
	//     win on the analytics window-function path.
	//   _wal_autocheckpoint=1000: checkpoint every 1000 frames (default
	//     also 1000, but we set it explicitly so future driver changes don't
	//     drift our durability profile).
	//
	// _txlock=immediate: every transaction here ends up writing. Taking the
	// write lock at BEGIN makes writers queue on busy_timeout; a deferred
	// transaction that reads first fails with SQLITE_BUSY_SNAPSHOT instead,
	// which no timeout can resolve.
	//
	// mmap_size is *not* set globally because some 32-bit ARM kernels OOM on
	// 256 MiB mmap regions. Operators who want it can set
	// `LITEMLFLOW_SQLITE_MMAP_MIB=256` and we'll layer it on after Open.
	dsn := fmt.Sprintf(
		"file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"+
			"&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"+
			"&_pragma=cache_size(-65536)&_pragma=temp_store(MEMORY)"+
			"&_pragma=wal_autocheckpoint(1000)&_txlock=immediate",
		path,
	)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// We rely on a small connection pool. SQLite supports many concurrent
	// readers but only one writer; the driver handles serialization.
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	db.SetConnMaxIdleTime(time.Minute)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	// Optional mmap (gated by env to avoid the 32-bit ARM OOM mode).
	if v := os.Getenv("LITEMLFLOW_SQLITE_MMAP_MIB"); v != "" {
		if mib, perr := strconv.ParseInt(v, 10, 64); perr == nil && mib > 0 {
			_, _ = db.ExecContext(ctx, fmt.Sprintf("PRAGMA mmap_size=%d", mib<<20))
		}
	}

	return &SQLiteStore{db: db, root: root}, nil
}

// DB returns the underlying *sql.DB, primarily for tests.
func (s *SQLiteStore) DB() *sql.DB { return s.db }

// Close releases resources.
func (s *SQLiteStore) Close() error { return s.db.Close() }

// Migrate brings the database to the latest schema version.
//
// Side-effects after a successful Apply:
//   - run ANALYZE so the SQLite query planner has up-to-date stats. Without
//     this, the analytics layer's headline query was 2-4× slower on cold
//     databases (measured in analytics_bench_test.go on the v1.1 release).
//   - PRAGMA optimize gives the planner a chance to update sqlite_stat1 for
//     tables it has been recently writing to (cheap; runs only when needed).
func (s *SQLiteStore) Migrate(ctx context.Context) error {
	if err := migrations.Apply(ctx, s.db); err != nil {
		return err
	}
	// Best-effort. ANALYZE is non-failing on healthy DBs; ignore the error
	// and let normal operation surface anything sinister.
	_, _ = s.db.ExecContext(ctx, "ANALYZE")
	_, _ = s.db.ExecContext(ctx, "PRAGMA optimize")
	return nil
}

// ----- experiments -----

// CreateExperiment inserts a new experiment and returns its assigned ID.
// Returns ErrAlreadyExists when the name is already used.
// If e.WorkspaceID is empty, it defaults to "default".
func (s *SQLiteStore) CreateExperiment(ctx context.Context, e *model.Experiment) (int64, error) {
	if err := invalidValue(model.ValidName(e.Name, 250)); err != nil {
		return 0, err
	}
	now := time.Now().UnixMilli()
	if e.CreationTime == 0 {
		e.CreationTime = now
	}
	if e.LastUpdateTime == 0 {
		e.LastUpdateTime = now
	}
	if e.LifecycleStage == "" {
		e.LifecycleStage = model.LifecycleActive
	}
	if e.WorkspaceID == "" {
		e.WorkspaceID = "default"
	}

	// One transaction: a tag failure must not leave a half-created experiment
	// behind that makes the client's retry fail with ALREADY_EXISTS.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO experiments(name, artifact_location, lifecycle_stage, creation_time, last_update_time, workspace_id)
		VALUES (?, ?, ?, ?, ?, ?)
	`, e.Name, e.ArtifactLocation, e.LifecycleStage, e.CreationTime, e.LastUpdateTime, e.WorkspaceID)
	if err != nil {
		if isUniqueViolation(err) {
			return 0, ErrAlreadyExists
		}
		return 0, fmt.Errorf("insert experiment: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if e.ArtifactLocation == "" {
		// Default to a proxy artifact URI rather than a server-local
		// filesystem path. This makes the MLflow client route uploads and
		// downloads through the server (HTTP), instead of trying to write
		// directly to a path that only exists on the server.
		// See docs/spec/api-mlflow-compat.md for the routing details.
		loc := "mlflow-artifacts:/" + strconv.FormatInt(id, 10)
		if _, err := tx.ExecContext(ctx,
			`UPDATE experiments SET artifact_location = ? WHERE id = ?`, loc, id); err != nil {
			return 0, err
		}
		e.ArtifactLocation = loc
	}
	for _, t := range e.Tags {
		if err := invalidValue(model.ValidKey(t.Key)); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO experiment_tags(experiment_id, key, value) VALUES (?, ?, ?)
			ON CONFLICT(experiment_id, key) DO UPDATE SET value = excluded.value
		`, id, t.Key, t.Value); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

// GetExperiment returns the experiment with the given ID.
func (s *SQLiteStore) GetExperiment(ctx context.Context, id int64) (*model.Experiment, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, artifact_location, lifecycle_stage, creation_time, last_update_time, workspace_id
		FROM experiments WHERE id = ?
	`, id)
	return s.scanExperiment(ctx, row, true)
}

// GetExperimentByName returns the experiment with the given name scoped to the
// "default" workspace. Preserved for backward compatibility; new code should use
// GetExperimentByNameInWorkspace.
func (s *SQLiteStore) GetExperimentByName(ctx context.Context, name string) (*model.Experiment, error) {
	return s.GetExperimentByNameInWorkspace(ctx, "default", name)
}

// GetExperimentByNameInWorkspace returns the experiment with the given name
// within the specified workspace.
func (s *SQLiteStore) GetExperimentByNameInWorkspace(ctx context.Context, workspaceID, name string) (*model.Experiment, error) {
	if workspaceID == "" {
		workspaceID = "default"
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, artifact_location, lifecycle_stage, creation_time, last_update_time, workspace_id
		FROM experiments WHERE name = ? AND workspace_id = ?
	`, name, workspaceID)
	return s.scanExperiment(ctx, row, true)
}

func (s *SQLiteStore) scanExperiment(ctx context.Context, row *sql.Row, withTags bool) (*model.Experiment, error) {
	var e model.Experiment
	if err := row.Scan(&e.ID, &e.Name, &e.ArtifactLocation, &e.LifecycleStage, &e.CreationTime, &e.LastUpdateTime, &e.WorkspaceID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if withTags {
		tags, err := s.getExperimentTags(ctx, e.ID)
		if err != nil {
			return nil, err
		}
		e.Tags = tags
	}
	return &e, nil
}

func (s *SQLiteStore) getExperimentTags(ctx context.Context, id int64) ([]model.KV, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM experiment_tags WHERE experiment_id = ? ORDER BY key`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.KV
	for rows.Next() {
		var kv model.KV
		if err := rows.Scan(&kv.Key, &kv.Value); err != nil {
			return nil, err
		}
		out = append(out, kv)
	}
	return out, rows.Err()
}

// UpdateExperiment renames an experiment.
func (s *SQLiteStore) UpdateExperiment(ctx context.Context, id int64, newName *string) error {
	if newName == nil {
		return nil
	}
	if err := invalidValue(model.ValidName(*newName, 250)); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	res, err := s.db.ExecContext(ctx,
		`UPDATE experiments SET name = ?, last_update_time = ? WHERE id = ?`, *newName, now, id)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrAlreadyExists
		}
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetExperimentLifecycle marks an experiment active or deleted.
func (s *SQLiteStore) SetExperimentLifecycle(ctx context.Context, id int64, stage string) error {
	if stage != model.LifecycleActive && stage != model.LifecycleDeleted {
		return fmt.Errorf("%w: invalid lifecycle stage %q", ErrInvalidValue, stage)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE experiments SET lifecycle_stage = ?, last_update_time = ? WHERE id = ?`,
		stage, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetExperimentTag upserts a tag on an experiment.
func (s *SQLiteStore) SetExperimentTag(ctx context.Context, id int64, key, value string) error {
	if err := invalidValue(model.ValidKey(key)); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO experiment_tags(experiment_id, key, value) VALUES (?, ?, ?)
		ON CONFLICT(experiment_id, key) DO UPDATE SET value = excluded.value
	`, id, key, value)
	return err
}

// ListProjects returns distinct values of the lmf.project tag plus the empty
// "no project" bucket, with the count of active experiments in each. The
// query is workspace-scoped; passing empty workspaceID falls back to "default".
func (s *SQLiteStore) ListProjects(ctx context.Context, workspaceID string) ([]ProjectSummary, error) {
	if workspaceID == "" {
		workspaceID = "default"
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT COALESCE(t.value, '') AS project, COUNT(*) AS n
		FROM experiments e
		LEFT JOIN experiment_tags t
		  ON t.experiment_id = e.id AND t.key = ?
		WHERE e.workspace_id = ? AND e.lifecycle_stage = 'active'
		GROUP BY project
		ORDER BY (project = '') ASC, project ASC
	`, ProjectTagKey, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProjectSummary
	for rows.Next() {
		var p ProjectSummary
		if err := rows.Scan(&p.Name, &p.Count); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SearchExperiments returns experiments matching opt. See filter.go for the
// supported filter syntax.
// If opt.WorkspaceID is empty, results are scoped to "default".
func (s *SQLiteStore) SearchExperiments(ctx context.Context, opt SearchOptions) (SearchResult[*model.Experiment], error) {
	if opt.MaxResults <= 0 {
		opt.MaxResults = 1000
	}
	if opt.MaxResults > 50000 {
		opt.MaxResults = 50000
	}
	stage := opt.LifecycleStage
	if stage == "" {
		stage = model.LifecycleActive
	}
	wsID := opt.WorkspaceID
	if wsID == "" {
		wsID = "default"
	}
	args := []any{}
	where := []string{}
	// TENANCY: scope to workspace
	where = append(where, "workspace_id = ?")
	args = append(args, wsID)
	if stage != "all" {
		where = append(where, "lifecycle_stage = ?")
		args = append(args, stage)
	}
	if f := strings.TrimSpace(opt.Filter); f != "" {
		clause, fargs, err := parseExperimentFilter(f)
		if err != nil {
			return SearchResult[*model.Experiment]{}, err
		}
		where = append(where, clause)
		args = append(args, fargs...)
	}
	// Keyset cursor: creation_time DESC with a unique id tie-break so paging is
	// deterministic and terminates (independent-review 2.4).
	kcols := []keysetCol{{expr: "creation_time", desc: true}, {expr: "id", desc: false}}
	if opt.PageToken != "" {
		cur, err := decodeCursor(opt.PageToken, len(kcols))
		if err != nil {
			return SearchResult[*model.Experiment]{}, err
		}
		pred, pargs := keysetPredicate(kcols, cur)
		where = append(where, pred)
		args = append(args, pargs...)
	}
	q := `SELECT id, name, artifact_location, lifecycle_stage, creation_time, last_update_time, workspace_id FROM experiments`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY " + keysetOrderClause(kcols) + " LIMIT ?"
	args = append(args, opt.MaxResults+1)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return SearchResult[*model.Experiment]{}, err
	}
	defer rows.Close()
	var out []*model.Experiment
	for rows.Next() {
		var e model.Experiment
		if err := rows.Scan(&e.ID, &e.Name, &e.ArtifactLocation, &e.LifecycleStage, &e.CreationTime, &e.LastUpdateTime, &e.WorkspaceID); err != nil {
			return SearchResult[*model.Experiment]{}, err
		}
		out = append(out, &e)
	}
	if err := rows.Err(); err != nil {
		return SearchResult[*model.Experiment]{}, err
	}

	var token string
	if len(out) > opt.MaxResults {
		out = out[:opt.MaxResults]
		last := out[len(out)-1]
		kcols[0].val = last.CreationTime
		kcols[1].val = last.ID
		token = encodeCursor(kcols)
	}
	if err := s.loadExperimentTags(ctx, out); err != nil {
		return SearchResult[*model.Experiment]{}, err
	}
	return SearchResult[*model.Experiment]{Items: out, NextPageToken: token}, nil
}

// tagBatchSize bounds the IN (...) list of the batched tag loaders, well under
// SQLite's bound-parameter limit.
const tagBatchSize = 500

// loadExperimentTags fills Tags for every experiment with one query per
// tagBatchSize experiments instead of one query per experiment (a page can
// hold up to 50k experiments).
func (s *SQLiteStore) loadExperimentTags(ctx context.Context, exps []*model.Experiment) error {
	byID := make(map[int64]*model.Experiment, len(exps))
	for _, e := range exps {
		byID[e.ID] = e
	}
	for start := 0; start < len(exps); start += tagBatchSize {
		end := min(start+tagBatchSize, len(exps))
		args := make([]any, 0, end-start)
		for _, e := range exps[start:end] {
			args = append(args, e.ID)
		}
		marks := strings.TrimRight(strings.Repeat("?,", len(args)), ",")
		rows, err := s.db.QueryContext(ctx,
			`SELECT experiment_id, key, value FROM experiment_tags WHERE experiment_id IN (`+marks+`) ORDER BY experiment_id, key`,
			args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			var kv model.KV
			if err := rows.Scan(&id, &kv.Key, &kv.Value); err != nil {
				_ = rows.Close()
				return err
			}
			if e := byID[id]; e != nil {
				e.Tags = append(e.Tags, kv)
			}
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return nil
}

// ----- runs -----

// GetRun returns the run with the given ID.
func (s *SQLiteStore) GetRun(ctx context.Context, id string) (*model.Run, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, experiment_id, COALESCE(name,''), status, start_time, end_time, artifact_uri, lifecycle_stage,
		       COALESCE(user_id,''), COALESCE(source_type,''), COALESCE(source_name,''), run_kind,
		       COALESCE(parent_run_id,'')
		FROM runs WHERE id = ?
	`, id)
	var r model.Run
	var endTime sql.NullInt64
	if err := row.Scan(&r.ID, &r.ExperimentID, &r.Name, &r.Status, &r.StartTime, &endTime, &r.ArtifactURI, &r.LifecycleStage, &r.UserID, &r.SourceType, &r.SourceName, &r.Kind, &r.ParentRunID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if endTime.Valid {
		v := endTime.Int64
		r.EndTime = &v
	}
	return &r, nil
}

// UpdateRun changes status, end_time, or name. nil pointers are ignored.
func (s *SQLiteStore) UpdateRun(ctx context.Context, id string, status *string, endTime *int64, name *string) error {
	sets := []string{}
	args := []any{}
	if status != nil {
		switch *status {
		case model.StatusRunning, model.StatusFinished, model.StatusFailed, model.StatusKilled, model.StatusScheduled:
		default:
			return fmt.Errorf("%w: invalid status %q", ErrInvalidValue, *status)
		}
		sets = append(sets, "status = ?")
		args = append(args, *status)
	}
	if endTime != nil {
		sets = append(sets, "end_time = ?")
		args = append(args, *endTime)
	}
	if name != nil {
		sets = append(sets, "name = ?")
		args = append(args, *name)
	}
	if len(sets) == 0 {
		return nil
	}
	// v1.5 time-travel: capture pre-state BEFORE opening the txn so the txn's
	// first statement is the UPDATE (write-first). This avoids a read→write
	// lock upgrade inside a deferred txn, which under concurrent writers can
	// fail with SQLITE_BUSY_SNAPSHOT. The mutation and its event then commit
	// atomically in one txn (independent-review P1).
	before := captureRunBefore(ctx, s.db, id)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	args = append(args, id)
	res, err := tx.ExecContext(ctx,
		`UPDATE runs SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if before != nil {
		if err := writeRunEvent(ctx, tx, EventRunUpdate, id, map[string]any{"before": before}); err != nil {
			return err
		}
	}
	if name != nil {
		// MLflow clients read the name from the mlflow.runName tag too; keep an
		// existing one from contradicting the renamed run.
		if old, ok := readTagValue(ctx, tx, id, runNameTag); ok && old != *name {
			if err := upsertTag(ctx, tx, id, model.KV{Key: runNameTag, Value: *name}); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// SetRunLifecycle marks a run active or deleted.
func (s *SQLiteStore) SetRunLifecycle(ctx context.Context, id, stage string) error {
	if stage != model.LifecycleActive && stage != model.LifecycleDeleted {
		return fmt.Errorf("%w: invalid lifecycle stage %q", ErrInvalidValue, stage)
	}
	// Capture pre-state before the txn (write-first; see UpdateRun).
	before := captureRunBefore(ctx, s.db, id)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`UPDATE runs SET lifecycle_stage = ? WHERE id = ?`, stage, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if before != nil {
		if err := writeRunEvent(ctx, tx, EventRunLifecycle, id, map[string]any{"before": before}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SearchRuns lists runs matching opt. See filter.go for the filter syntax and
// parseRunOrder for order_by.
func (s *SQLiteStore) SearchRuns(ctx context.Context, opt SearchOptions) (SearchResult[*model.Run], error) {
	if opt.MaxResults <= 0 {
		opt.MaxResults = 1000
	}
	if opt.MaxResults > 50000 {
		opt.MaxResults = 50000
	}
	stage := opt.LifecycleStage
	if stage == "" {
		stage = model.LifecycleActive
	}
	baseArgs := []any{}
	where := []string{}
	if len(opt.ExperimentIDs) > 0 {
		marks := strings.TrimRight(strings.Repeat("?,", len(opt.ExperimentIDs)), ",")
		where = append(where, "experiment_id IN ("+marks+")")
		for _, id := range opt.ExperimentIDs {
			baseArgs = append(baseArgs, id)
		}
	}
	if opt.WorkspaceID != "" {
		// TENANCY: without this, an empty or foreign experiment_ids list
		// would return runs from every workspace.
		where = append(where, "experiment_id IN (SELECT id FROM experiments WHERE workspace_id = ?)")
		baseArgs = append(baseArgs, opt.WorkspaceID)
	}
	if stage != "all" {
		where = append(where, "lifecycle_stage = ?")
		baseArgs = append(baseArgs, stage)
	}
	if f := strings.TrimSpace(opt.Filter); f != "" {
		clause, fargs, err := parseRunFilter(f)
		if err != nil {
			return SearchResult[*model.Run]{}, err
		}
		where = append(where, clause)
		baseArgs = append(baseArgs, fargs...)
	}
	orderCols, err := parseRunOrder(opt.OrderBy)
	if err != nil {
		return SearchResult[*model.Run]{}, err
	}
	hasComputed := false
	for _, c := range orderCols {
		if c.computed {
			hasComputed = true
			break
		}
	}

	const baseSelect = `id, experiment_id, COALESCE(name,''), status, start_time, end_time, artifact_uri,
		       lifecycle_stage, COALESCE(user_id,''), COALESCE(source_type,''), COALESCE(source_name,''), run_kind,
		       COALESCE(parent_run_id,'')`

	scanRun := func(rows *sql.Rows, extra []any) (*model.Run, error) {
		var r model.Run
		var endTime sql.NullInt64
		dest := []any{&r.ID, &r.ExperimentID, &r.Name, &r.Status, &r.StartTime, &endTime, &r.ArtifactURI,
			&r.LifecycleStage, &r.UserID, &r.SourceType, &r.SourceName, &r.Kind, &r.ParentRunID}
		dest = append(dest, extra...)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if endTime.Valid {
			v := endTime.Int64
			r.EndTime = &v
		}
		return &r, nil
	}

	if !hasComputed {
		// Flat path: order columns are run attributes only. Keyset cursor
		// values come straight from the *model.Run.
		kcols := make([]keysetCol, len(orderCols))
		for i, c := range orderCols {
			kcols[i] = keysetCol{expr: runColExpr(c.key), desc: c.desc}
		}
		args := append([]any{}, baseArgs...)
		if opt.PageToken != "" {
			cur, err := decodeCursor(opt.PageToken, len(kcols))
			if err != nil {
				return SearchResult[*model.Run]{}, err
			}
			pred, pargs := keysetPredicate(kcols, cur)
			where = append(where, pred)
			args = append(args, pargs...)
		}
		q := "SELECT " + baseSelect + " FROM runs"
		if len(where) > 0 {
			q += " WHERE " + strings.Join(where, " AND ")
		}
		q += " ORDER BY " + keysetOrderClause(kcols) + " LIMIT ?"
		args = append(args, opt.MaxResults+1)

		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return SearchResult[*model.Run]{}, err
		}
		defer rows.Close()
		var out []*model.Run
		for rows.Next() {
			r, err := scanRun(rows, nil)
			if err != nil {
				return SearchResult[*model.Run]{}, err
			}
			out = append(out, r)
		}
		if err := rows.Err(); err != nil {
			return SearchResult[*model.Run]{}, err
		}
		var token string
		if len(out) > opt.MaxResults {
			out = out[:opt.MaxResults]
			last := out[len(out)-1]
			for i := range kcols {
				kcols[i].val = runColValue(last, orderCols[i].key)
			}
			token = encodeCursor(kcols)
		}
		return SearchResult[*model.Run]{Items: out, NextPageToken: token}, nil
	}

	// Computed path: at least one order column is metrics./params./tags.
	// Project each user-specified order column as ord{i} in an inner query,
	// then order/paginate on the outer query referencing those aliases. This
	// "wrapped subquery" keeps the keyset predicate free of embedded args and
	// lets nullable computed columns be totally ordered: a run missing the key
	// sorts last in BOTH directions via a null-rank companion key.
	nUser := len(orderCols) - 1 // trailing element is the id tie-break
	projExprs := make([]string, 0, nUser)
	projArgs := make([]any, 0, nUser)
	kcols := make([]keysetCol, 0, nUser*2+1)
	for i := 0; i < nUser; i++ {
		c := orderCols[i]
		alias := fmt.Sprintf("ord%d", i)
		if c.computed {
			projExprs = append(projExprs, c.proj+" AS "+alias)
			projArgs = append(projArgs, c.arg)
			// present=0 sorts before missing=1 (NULLs last), then the value.
			// Within the all-missing group the coalesced value is constant, so
			// ordering falls through to the id tie-break.
			sentinel := "0"
			if c.textSentinel {
				sentinel = "''"
			}
			kcols = append(kcols,
				keysetCol{expr: "(" + alias + " IS NULL)", desc: false},
				keysetCol{expr: "COALESCE(" + alias + ", " + sentinel + ")", desc: c.desc},
			)
		} else {
			projExprs = append(projExprs, runColExpr(c.key)+" AS "+alias)
			kcols = append(kcols, keysetCol{expr: alias, desc: c.desc})
		}
	}
	kcols = append(kcols, keysetCol{expr: "id", desc: false}) // unique tie-break

	inner := "SELECT " + baseSelect + ", " + strings.Join(projExprs, ", ") + " FROM runs"
	if len(where) > 0 {
		inner += " WHERE " + strings.Join(where, " AND ")
	}
	// Arg order mirrors textual order: inner SELECT projections, inner WHERE
	// base filters, outer keyset predicate, LIMIT.
	args := append([]any{}, projArgs...)
	args = append(args, baseArgs...)
	outerWhere := ""
	if opt.PageToken != "" {
		cur, err := decodeCursor(opt.PageToken, len(kcols))
		if err != nil {
			return SearchResult[*model.Run]{}, err
		}
		pred, pargs := keysetPredicate(kcols, cur)
		outerWhere = " WHERE " + pred
		args = append(args, pargs...)
	}
	q := "SELECT * FROM (" + inner + ")" + outerWhere +
		" ORDER BY " + keysetOrderClause(kcols) + " LIMIT ?"
	args = append(args, opt.MaxResults+1)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return SearchResult[*model.Run]{}, err
	}
	defer rows.Close()
	var out []*model.Run
	var ordRows [][]any
	for rows.Next() {
		ordVals := make([]any, nUser)
		ptrs := make([]any, nUser)
		for i := range ordVals {
			ptrs[i] = &ordVals[i]
		}
		r, err := scanRun(rows, ptrs)
		if err != nil {
			return SearchResult[*model.Run]{}, err
		}
		// modernc returns TEXT as []byte; normalize so cursor JSON round-trips
		// to the same value the SQL COALESCE comparison sees.
		for i, v := range ordVals {
			if b, ok := v.([]byte); ok {
				ordVals[i] = string(b)
			}
		}
		out = append(out, r)
		ordRows = append(ordRows, ordVals)
	}
	if err := rows.Err(); err != nil {
		return SearchResult[*model.Run]{}, err
	}
	var token string
	if len(out) > opt.MaxResults {
		out = out[:opt.MaxResults]
		lastOrd := ordRows[opt.MaxResults-1]
		ki := 0
		for i := 0; i < nUser; i++ {
			c := orderCols[i]
			if c.computed {
				v := lastOrd[i]
				if v == nil {
					kcols[ki].val = int64(1) // missing: null-rank = 1
				} else {
					kcols[ki].val = int64(0)
				}
				ki++
				if v == nil {
					if c.textSentinel {
						kcols[ki].val = ""
					} else {
						kcols[ki].val = int64(0)
					}
				} else {
					kcols[ki].val = v
				}
				ki++
			} else {
				kcols[ki].val = lastOrd[i]
				ki++
			}
		}
		kcols[ki].val = out[len(out)-1].ID
		token = encodeCursor(kcols)
	}
	return SearchResult[*model.Run]{Items: out, NextPageToken: token}, nil
}

// SearchRunsByName returns active runs whose name contains query (case-insensitive),
// scoped to workspace, ordered by start_time DESC, limited to max rows.
func (s *SQLiteStore) SearchRunsByName(ctx context.Context, workspaceID, query string, max int) ([]*model.Run, error) {
	if workspaceID == "" {
		workspaceID = "default"
	}
	if max <= 0 {
		max = 4
	}
	if max > 50 {
		max = 50
	}
	escaped := escapeLike(query)
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.id, r.experiment_id, COALESCE(r.name,''), r.status, r.start_time, r.end_time, r.artifact_uri,
		       r.lifecycle_stage, COALESCE(r.user_id,''), COALESCE(r.source_type,''), COALESCE(r.source_name,''), r.run_kind
		FROM runs r
		JOIN experiments e ON e.id = r.experiment_id
		WHERE e.workspace_id = ?
		  AND r.lifecycle_stage = 'active'
		  AND (r.name LIKE ? ESCAPE '\' OR r.id LIKE ? ESCAPE '\')
		ORDER BY r.start_time DESC
		LIMIT ?
	`, workspaceID, "%"+escaped+"%", escaped+"%", max)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Run
	for rows.Next() {
		var r model.Run
		var endTime sql.NullInt64
		if err := rows.Scan(&r.ID, &r.ExperimentID, &r.Name, &r.Status, &r.StartTime, &endTime, &r.ArtifactURI,
			&r.LifecycleStage, &r.UserID, &r.SourceType, &r.SourceName, &r.Kind); err != nil {
			return nil, err
		}
		if endTime.Valid {
			v := endTime.Int64
			r.EndTime = &v
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// runOrderCol is one parsed ORDER BY component for SearchRuns.
//
// For run attributes (computed == false) key is the logical column used to
// extract the cursor value from a *model.Run via runColValue/runColExpr.
//
// For metrics./params./tags. order keys (computed == true) the value lives in
// a child table, so proj holds a correlated subquery projected as an ord{i}
// alias and arg is the bound metric/param/tag key. textSentinel selects the
// COALESCE sentinel (empty string for text params/tags, 0 for numeric
// metrics) used when the run is missing the key.
type runOrderCol struct {
	key          string // attribute: "start_time" | "end_time" | "status" | "id"
	desc         bool
	computed     bool
	proj         string // correlated subquery, contains exactly one '?'
	arg          any    // bound key for proj
	textSentinel bool
}

// Correlated-subquery projections for computed order columns. Each contains
// exactly one '?' bound to the metric/param/tag key.
const (
	metricOrderProj = `(SELECT value FROM metrics_latest WHERE metrics_latest.run_id = runs.id AND metrics_latest.key = ?)`
	paramOrderProj  = `(SELECT value FROM params WHERE params.run_id = runs.id AND params.key = ? LIMIT 1)`
	tagOrderProj    = `(SELECT value FROM tags WHERE tags.run_id = runs.id AND tags.key = ? LIMIT 1)`
)

// runColExpr returns the SQL expression for a run order column. end_time is
// nullable, so COALESCE keeps it out of the keyset comparison (NULL comparisons
// would otherwise break the cursor); -1 is below any real unix-ms timestamp.
func runColExpr(key string) string {
	switch key {
	case "end_time":
		return "COALESCE(end_time, -1)"
	case "name":
		// name is nullable; '' keeps it out of the keyset NULL trap and
		// matches the COALESCE(name,'') projected into *model.Run.Name.
		return "COALESCE(name, '')"
	}
	return key
}

// runColValue extracts the cursor value for a run order column.
func runColValue(r *model.Run, key string) any {
	switch key {
	case "start_time":
		return r.StartTime
	case "end_time":
		if r.EndTime != nil {
			return *r.EndTime
		}
		return int64(-1)
	case "status":
		return r.Status
	case "name":
		return r.Name
	default: // id
		return r.ID
	}
}

// parseRunOrder maps MLflow order-by syntax (`attributes.start_time DESC`) to a
// safe ordered column list built from a whitelist, always ending with a unique
// `id` tie-break so the total order is deterministic (required for a stable
// keyset cursor).
func parseRunOrder(order []string) ([]runOrderCol, error) {
	var cols []runOrderCol
	for _, o := range order {
		field, desc, err := parseOrderBy(o)
		if err != nil {
			return nil, err
		}
		if field == "" {
			continue
		}
		entity, key, ok := splitEntity(field)
		if ok && key == "" {
			return nil, invalidFilter("empty key in order_by %q", o)
		}
		switch {
		case ok && entity == "metric":
			cols = append(cols, runOrderCol{desc: desc, computed: true, proj: metricOrderProj, arg: key})
		case ok && entity == "param":
			cols = append(cols, runOrderCol{desc: desc, computed: true, proj: paramOrderProj, arg: key, textSentinel: true})
		case ok && entity == "tag":
			cols = append(cols, runOrderCol{desc: desc, computed: true, proj: tagOrderProj, arg: key, textSentinel: true})
		default:
			col, _, known := runAttrColumn(key)
			if !ok || !known || col == "user_id" || col == "artifact_uri" {
				return nil, invalidFilter("unsupported order_by column %q", field)
			}
			cols = append(cols, runOrderCol{key: col, desc: desc})
		}
	}
	if len(cols) == 0 {
		cols = []runOrderCol{{key: "start_time", desc: true}}
	}
	cols = append(cols, runOrderCol{key: "id", desc: false}) // unique tie-break
	return cols, nil
}

// --- keyset pagination (independent-review 2.4) ------------------------------
//
// SearchRuns/SearchExperiments previously emitted a NextPageToken but never
// consumed PageToken, so a paging client looped on page one and duplicated
// rows. A keyset cursor encodes the last row's order-key values as an opaque
// token; the next page selects rows strictly after the cursor under the same
// deterministic (order-by + unique id) total order.

type keysetCol struct {
	expr string // SQL expression in ORDER BY and the cursor predicate
	desc bool
	val  any // last-row value, set only when emitting a token
}

func keysetOrderClause(cols []keysetCol) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		dir := "ASC"
		if c.desc {
			dir = "DESC"
		}
		parts[i] = c.expr + " " + dir
	}
	return strings.Join(parts, ", ")
}

func encodeCursor(cols []keysetCol) string {
	vals := make([]any, len(cols))
	for i, c := range cols {
		vals[i] = c.val
	}
	b, _ := json.Marshal(vals)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(token string, n int) ([]any, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, fmt.Errorf("%w: malformed page_token", ErrInvalidFilter)
	}
	var vals []any
	if err := json.Unmarshal(raw, &vals); err != nil {
		return nil, fmt.Errorf("%w: malformed page_token", ErrInvalidFilter)
	}
	if len(vals) != n {
		return nil, fmt.Errorf("%w: page_token does not match order_by", ErrInvalidFilter)
	}
	return vals, nil
}

// keysetPredicate builds the lexicographic "row strictly after the cursor"
// clause for the given columns and decoded cursor values.
func keysetPredicate(cols []keysetCol, cur []any) (string, []any) {
	var ors []string
	var args []any
	for i := range cols {
		var ands []string
		for j := 0; j < i; j++ {
			ands = append(ands, cols[j].expr+" = ?")
			args = append(args, cur[j])
		}
		cmp := ">"
		if cols[i].desc {
			cmp = "<"
		}
		ands = append(ands, cols[i].expr+" "+cmp+" ?")
		args = append(args, cur[i])
		ors = append(ors, "("+strings.Join(ands, " AND ")+")")
	}
	return "(" + strings.Join(ors, " OR ") + ")", args
}

// ----- metrics, params, tags -----

// LogMetric writes a single metric observation.
func (s *SQLiteStore) LogMetric(ctx context.Context, runID string, m model.Metric) error {
	return s.LogMetrics(ctx, runID, []model.Metric{m})
}

// DeleteTag removes a tag. Returns ErrNotFound if absent.
func (s *SQLiteStore) DeleteTag(ctx context.Context, runID, key string) error {
	// before-value read happens before the txn (write-first; see UpdateRun).
	beforeVal, hadBefore := readTagValue(ctx, s.db, runID, key)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE run_id = ? AND key = ?`, runID, key)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if hadBefore {
		if err := writeRunEvent(ctx, tx, EventTagDelete, runID, map[string]any{
			"key":    key,
			"before": beforeVal,
		}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// readTagValue returns (value, true) if a tag exists for (runID, key),
// or ("", false) otherwise. Used by SetTag/DeleteTag to capture the
// pre-state for time-travel events.
func readTagValue(ctx context.Context, q dbtx, runID, key string) (string, bool) {
	row := q.QueryRowContext(ctx,
		`SELECT value FROM tags WHERE run_id = ? AND key = ?`, runID, key)
	var v string
	if err := row.Scan(&v); err != nil {
		return "", false
	}
	return v, true
}

// GetMetricHistory returns observations for one metric key on one run.
// opt.MaxResults=0 returns all points. Otherwise it pages using a
// simple "timestamp:step" cursor encoded as base64.
func (s *SQLiteStore) GetMetricHistory(ctx context.Context, runID, key string, opt MetricHistoryOptions) ([]model.Metric, string, error) {
	args := []any{runID, key}
	q := `SELECT key, value, timestamp, step FROM metrics WHERE run_id = ? AND key = ?`
	if opt.AsOf > 0 {
		q += " AND timestamp <= ?"
		args = append(args, opt.AsOf)
	}

	if opt.PageToken != "" {
		ts, step, err := decodeMetricPageToken(opt.PageToken)
		if err != nil {
			// Silently ignoring a bad token restarted at page one, so a
			// paging client looped forever.
			return nil, "", invalidFilter("malformed page_token")
		}
		q += ` AND (timestamp > ? OR (timestamp = ? AND step > ?))`
		args = append(args, ts, ts, step)
	}
	q += ` ORDER BY timestamp ASC, step ASC`

	if opt.MaxResults > 0 {
		q += ` LIMIT ?`
		args = append(args, opt.MaxResults+1)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []model.Metric
	for rows.Next() {
		var m model.Metric
		if err := rows.Scan(&m.Key, &m.Value, &m.Timestamp, &m.Step); err != nil {
			return nil, "", err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	var nextToken string
	if opt.MaxResults > 0 && len(out) > opt.MaxResults {
		out = out[:opt.MaxResults]
		last := out[len(out)-1]
		nextToken = encodeMetricPageToken(last.Timestamp, last.Step)
	}
	return out, nextToken, nil
}

// encodeMetricPageToken encodes a (timestamp, step) cursor as a simple string.
func encodeMetricPageToken(ts, step int64) string {
	return fmt.Sprintf("%d:%d", ts, step)
}

// decodeMetricPageToken decodes a page token produced by encodeMetricPageToken.
func decodeMetricPageToken(tok string) (ts, step int64, err error) {
	parts := strings.SplitN(tok, ":", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid page token")
	}
	ts, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, err
	}
	step, err = strconv.ParseInt(parts[1], 10, 64)
	return ts, step, err
}

// GetMetricHistoryDownsampled fetches all metric points for (runID, key) and
// reduces them to at most target points using the LTTB algorithm.
// Returns (downsampled, totalRawCount, error).
func (s *SQLiteStore) GetMetricHistoryDownsampled(ctx context.Context, runID, key string, target int, asOf int64) ([]model.Metric, int64, error) {
	// Fetch all points (no pagination; we need the full series for LTTB).
	all, _, err := s.GetMetricHistory(ctx, runID, key, MetricHistoryOptions{AsOf: asOf})
	if err != nil {
		return nil, 0, err
	}
	total := int64(len(all))
	return DownsampleLTTB(all, target), total, nil
}

// GetLatestMetrics returns the most recent value of every metric for a run.
func (s *SQLiteStore) GetLatestMetrics(ctx context.Context, runID string) ([]model.Metric, error) {
	return s.GetLatestMetricsAsOf(ctx, runID, 0)
}

// GetLatestMetricsAsOf returns the latest metric per key whose timestamp
// is at-or-before asOfMs. asOfMs <= 0 disables the filter (current state).
//
// v1.5 time-travel: the naive "GetLatestMetrics + handler-side filter"
// approach silently drops metric keys whose latest point is post-asOf
// even when an earlier observation predates asOf — this is what the
// independent review flagged as critical (C1). The fix: do the per-key
// "latest observation <= asOf" reduction in SQL.
func (s *SQLiteStore) GetLatestMetricsAsOf(ctx context.Context, runID string, asOfMs int64) ([]model.Metric, error) {
	q := `SELECT key, value, timestamp, step FROM metrics_latest WHERE run_id = ? ORDER BY key ASC`
	args := []any{runID}
	if asOfMs > 0 {
		q = `
		SELECT key, value, timestamp, step FROM metrics m1
		WHERE run_id = ?
		  AND (timestamp, step) = (
			SELECT timestamp, step FROM metrics m2
			WHERE m2.run_id = m1.run_id AND m2.key = m1.key AND m2.timestamp <= ?
			ORDER BY timestamp DESC, step DESC LIMIT 1
		  )
		ORDER BY key ASC`
		args = append(args, asOfMs)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Metric
	for rows.Next() {
		var m model.Metric
		if err := rows.Scan(&m.Key, &m.Value, &m.Timestamp, &m.Step); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetParams returns all params on a run.
func (s *SQLiteStore) GetParams(ctx context.Context, runID string) ([]model.Param, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM params WHERE run_id = ? ORDER BY key`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Param
	for rows.Next() {
		var p model.Param
		if err := rows.Scan(&p.Key, &p.Value); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetTags returns all tags on a run.
func (s *SQLiteStore) GetTags(ctx context.Context, runID string) ([]model.KV, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM tags WHERE run_id = ? ORDER BY key`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.KV
	for rows.Next() {
		var kv model.KV
		if err := rows.Scan(&kv.Key, &kv.Value); err != nil {
			return nil, err
		}
		out = append(out, kv)
	}
	return out, rows.Err()
}

// ----- prompts -----

// CreatePrompt creates a new prompt version, auto-incrementing the version
// number per name. If identical content already exists for this name, the
// existing version is returned (idempotency).
//
// There is a benign race window: two concurrent CreatePrompt calls with the
// same content can both pass the pre-check and proceed to insert. The second
// will collide on the (name, version) PK and the call returns an error.
// Callers should retry; in practice CreatePrompt is rarely contended and
// the cost of a stronger lock is not worth the throughput hit.
func (s *SQLiteStore) CreatePrompt(ctx context.Context, workspaceID string, p *model.Prompt) (int64, error) {
	if workspaceID == "" {
		workspaceID = "default"
	}
	p.WorkspaceID = workspaceID
	if err := invalidValue(model.ValidName(p.Name, 250)); err != nil {
		return 0, err
	}
	hash := sha256.Sum256([]byte(p.Content))
	p.ContentHash = hex.EncodeToString(hash[:])
	if p.CreatedAt == 0 {
		p.CreatedAt = time.Now().UnixMilli()
	}

	// MAX(version)+1 then INSERT races with a concurrent create of the same
	// prompt name (UNIQUE violation or SQLITE_BUSY_SNAPSHOT); retry the txn
	// like CreateModelVersion. The identical-content dedup lookup runs inside
	// the retried txn so a racing create of the same content resolves to the
	// version the winner inserted instead of minting a duplicate.
	err := retryWriteRace(ctx, func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		// Reuse identical content under the same name if it already exists.
		var existingVersion sql.NullInt64
		err = tx.QueryRowContext(ctx, `SELECT version FROM prompts WHERE workspace_id = ? AND name = ? AND content_hash = ? ORDER BY version DESC LIMIT 1`,
			workspaceID, p.Name, p.ContentHash).Scan(&existingVersion)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if existingVersion.Valid {
			p.Version = existingVersion.Int64
			return nil
		}

		var nextVersion int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) + 1 FROM prompts WHERE workspace_id = ? AND name = ?`,
			workspaceID, p.Name).Scan(&nextVersion); err != nil {
			return err
		}
		p.Version = nextVersion
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO prompts(workspace_id, name, version, content, content_hash, created_at, created_by, description)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, workspaceID, p.Name, p.Version, p.Content, p.ContentHash, p.CreatedAt, nilIfEmpty(p.CreatedBy), nilIfEmpty(p.Description)); err != nil {
			return fmt.Errorf("insert prompt: %w", err)
		}
		return tx.Commit()
	})
	if err != nil {
		return 0, err
	}
	return p.Version, nil
}

// ListPrompts returns the latest version of each prompt name, newest first.
// Implemented as a window-function-free query: pick MAX(version) per name then
// join back. Modernc/sqlite supports window functions but the join form keeps
// the query plan obvious.
func (s *SQLiteStore) ListPrompts(ctx context.Context, workspaceID string) ([]*model.Prompt, error) {
	if workspaceID == "" {
		workspaceID = "default"
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.name, p.version, p.content, p.content_hash, p.created_at,
		       COALESCE(p.created_by,''), COALESCE(p.description,'')
		FROM prompts p
		JOIN (SELECT name, MAX(version) AS v FROM prompts WHERE workspace_id = ? GROUP BY name) latest
		  ON p.name = latest.name AND p.version = latest.v
		WHERE p.workspace_id = ?
		ORDER BY p.created_at DESC
	`, workspaceID, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Prompt
	for rows.Next() {
		var p model.Prompt
		if err := rows.Scan(&p.Name, &p.Version, &p.Content, &p.ContentHash,
			&p.CreatedAt, &p.CreatedBy, &p.Description); err != nil {
			return nil, err
		}
		p.WorkspaceID = workspaceID
		out = append(out, &p)
	}
	return out, rows.Err()
}

// GetLatestPrompt returns the highest-versioned prompt with the given name.
func (s *SQLiteStore) GetLatestPrompt(ctx context.Context, workspaceID, name string) (*model.Prompt, error) {
	if workspaceID == "" {
		workspaceID = "default"
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT name, version, content, content_hash, created_at, COALESCE(created_by,''), COALESCE(description,'')
		FROM prompts WHERE workspace_id = ? AND name = ? ORDER BY version DESC LIMIT 1
	`, workspaceID, name)
	return scanPrompt(row, workspaceID)
}

// GetPromptVersion returns a specific prompt version.
func (s *SQLiteStore) GetPromptVersion(ctx context.Context, workspaceID, name string, version int64) (*model.Prompt, error) {
	if workspaceID == "" {
		workspaceID = "default"
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT name, version, content, content_hash, created_at, COALESCE(created_by,''), COALESCE(description,'')
		FROM prompts WHERE workspace_id = ? AND name = ? AND version = ?
	`, workspaceID, name, version)
	return scanPrompt(row, workspaceID)
}

// ListPromptVersions returns all versions of a prompt newest first.
func (s *SQLiteStore) ListPromptVersions(ctx context.Context, workspaceID, name string) ([]*model.Prompt, error) {
	if workspaceID == "" {
		workspaceID = "default"
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT name, version, content, content_hash, created_at, COALESCE(created_by,''), COALESCE(description,'')
		FROM prompts WHERE workspace_id = ? AND name = ? ORDER BY version DESC
	`, workspaceID, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Prompt
	for rows.Next() {
		var p model.Prompt
		if err := rows.Scan(&p.Name, &p.Version, &p.Content, &p.ContentHash, &p.CreatedAt, &p.CreatedBy, &p.Description); err != nil {
			return nil, err
		}
		p.WorkspaceID = workspaceID
		out = append(out, &p)
	}
	return out, rows.Err()
}

// SetPromptAlias upserts an alias (e.g., "production") to a specific version
// within the given workspace.
func (s *SQLiteStore) SetPromptAlias(ctx context.Context, workspaceID, name, alias string, version int64) error {
	if workspaceID == "" {
		workspaceID = "default"
	}
	// Confirm version exists in this workspace.
	if _, err := s.GetPromptVersion(ctx, workspaceID, name, version); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO prompt_aliases(workspace_id, name, alias, version) VALUES (?, ?, ?, ?)
		ON CONFLICT(workspace_id, name, alias) DO UPDATE SET version = excluded.version
	`, workspaceID, name, alias, version)
	return err
}

// GetPromptByAlias resolves an alias to a prompt version within the workspace.
func (s *SQLiteStore) GetPromptByAlias(ctx context.Context, workspaceID, name, alias string) (*model.Prompt, error) {
	if workspaceID == "" {
		workspaceID = "default"
	}
	var v int64
	err := s.db.QueryRowContext(ctx, `SELECT version FROM prompt_aliases WHERE workspace_id = ? AND name = ? AND alias = ?`, workspaceID, name, alias).Scan(&v)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.GetPromptVersion(ctx, workspaceID, name, v)
}

// ListPromptAliases returns every alias of a prompt as alias → version.
func (s *SQLiteStore) ListPromptAliases(ctx context.Context, workspaceID, name string) (map[string]int64, error) {
	if workspaceID == "" {
		workspaceID = "default"
	}
	rows, err := s.db.QueryContext(ctx, `SELECT alias, version FROM prompt_aliases WHERE workspace_id = ? AND name = ?`, workspaceID, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var alias string
		var version int64
		if err := rows.Scan(&alias, &version); err != nil {
			return nil, err
		}
		out[alias] = version
	}
	return out, rows.Err()
}

func scanPrompt(row *sql.Row, workspaceID string) (*model.Prompt, error) {
	var p model.Prompt
	if err := row.Scan(&p.Name, &p.Version, &p.Content, &p.ContentHash, &p.CreatedAt, &p.CreatedBy, &p.Description); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	p.WorkspaceID = workspaceID
	return &p, nil
}

// ----- evals -----

// CreateEval inserts an eval record. The associated run with run_kind='eval'
// must already exist.
func (s *SQLiteStore) CreateEval(ctx context.Context, e *model.Eval) error {
	if err := assertRunExists(ctx, s.db, e.RunID); err != nil {
		return err
	}
	targetJSON, err := json.Marshal(e.TargetRunIDs)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO evals(run_id, target_run_ids, dataset_ref, score, metrics_json)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(run_id) DO UPDATE SET
		  target_run_ids = excluded.target_run_ids,
		  dataset_ref    = excluded.dataset_ref,
		  score          = excluded.score,
		  metrics_json   = excluded.metrics_json
	`, e.RunID, string(targetJSON), nilIfEmpty(e.DatasetRef), e.Score, nilIfEmpty(e.MetricsJSON))
	return err
}

// GetEval returns the eval payload for a given run.
func (s *SQLiteStore) GetEval(ctx context.Context, runID string) (*model.Eval, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT run_id, target_run_ids, COALESCE(dataset_ref,''), score, COALESCE(metrics_json,'')
		FROM evals WHERE run_id = ?
	`, runID)
	var e model.Eval
	var targets string
	var score sql.NullFloat64
	if err := row.Scan(&e.RunID, &targets, &e.DatasetRef, &score, &e.MetricsJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if score.Valid {
		v := score.Float64
		e.Score = &v
	}
	if err := json.Unmarshal([]byte(targets), &e.TargetRunIDs); err != nil {
		return nil, err
	}
	return &e, nil
}

// ----- run notes -----

// SetRunNote upserts a markdown note for a run.
// If content is empty the note row is deleted (no-op if it doesn't exist).
func (s *SQLiteStore) SetRunNote(ctx context.Context, runID, content, user string) error {
	if err := assertRunExists(ctx, s.db, runID); err != nil {
		return err
	}
	if content == "" {
		_, err := s.db.ExecContext(ctx, `DELETE FROM run_notes WHERE run_id = ?`, runID)
		return err
	}
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO run_notes(run_id, content, updated_at, updated_by) VALUES (?, ?, ?, ?)
		ON CONFLICT(run_id) DO UPDATE SET content = excluded.content, updated_at = excluded.updated_at, updated_by = excluded.updated_by
	`, runID, content, now, nilIfEmpty(user))
	return err
}

// GetRunNote returns the note for a run. Returns ErrNotFound if absent.
func (s *SQLiteStore) GetRunNote(ctx context.Context, runID string) (content, updatedBy string, updatedAt int64, err error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT content, COALESCE(updated_by,''), updated_at FROM run_notes WHERE run_id = ?
	`, runID)
	if scanErr := row.Scan(&content, &updatedBy, &updatedAt); scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return "", "", 0, ErrNotFound
		}
		return "", "", 0, scanErr
	}
	return content, updatedBy, updatedAt, nil
}

// ----- datasets / log_inputs -----

// LogInputs records dataset linkages for a run. Each dataset is upserted
// (idempotent on name+digest); the input row and its tags are inserted fresh
// each call to match MLflow's semantics (duplicate calls are additive).
//
// v2.1 T4.17: writes by default go to the v1.2 surface (datasets_v2 +
// dataset_inputs_v2). The v0.3 tables (datasets, dataset_inputs,
// dataset_input_tags) are written ONLY when the operator opts in via
// LITEMLFLOW_ENABLE_DATASETS_V03_WRITES — preserved for external tools
// that query the v0.3 schema directly. GetRunDatasets reads from both
// sources and deduplicates by (name, digest).
func (s *SQLiteStore) LogInputs(ctx context.Context, runID string, inputs []model.DatasetInput) error {
	if len(inputs) == 0 {
		return nil
	}
	if err := assertRunExists(ctx, s.db, runID); err != nil {
		return err
	}
	// SQLite WAL mode: two deferred txns that both do "SELECT for existence
	// check, then INSERT" can race — the second commits hit SQLITE_BUSY_SNAPSHOT
	// (517) because its read-snapshot pre-dates the first's WAL write.
	// Retry the whole LogInputs op on these transient errors. The operation
	// is idempotent on (workspace, name, digest) so a retry is safe.
	// Verified under TestLogInputsConcurrentMirror (8 goroutines, same key).
	const maxAttempts = 6
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err := s.logInputsOnce(ctx, runID, inputs)
		if err == nil {
			return nil
		}
		if !isSnapshotRaceErr(err) {
			return err
		}
		// Brief backoff before retry; final attempt returns the underlying err.
		if attempt < maxAttempts-1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * 5 * time.Millisecond):
			}
		}
	}
	return fmt.Errorf("LogInputs: snapshot-race retries exhausted (%d attempts)", maxAttempts)
}

// retryWriteRace runs fn (one complete transaction) and retries it with a
// short backoff when it fails on a "read MAX(version), then INSERT" race: a
// UNIQUE violation from a peer that committed the same version first, or
// SQLITE_BUSY_SNAPSHOT because the peer's commit invalidated our snapshot.
func retryWriteRace(ctx context.Context, fn func() error) error {
	const maxAttempts = 6
	var err error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err = fn()
		if err == nil || !(isUniqueViolation(err) || isSnapshotRaceErr(err)) {
			return err
		}
		if attempt < maxAttempts-1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * 5 * time.Millisecond):
			}
		}
	}
	return err
}

// isSnapshotRaceErr matches SQLite transient busy/snapshot errors that
// indicate a writer-pairing race rather than a real failure. Retry is
// safe for any idempotent operation.
//
// Substring match is kept narrow: bare "(5)" or "(517)" would also
// match unrelated parser errors like "syntax error at column (5)".
// modernc.org/sqlite's busy errors always include the explicit
// "SQLITE_BUSY" symbol or "database is locked" prose; nothing else does.
func isSnapshotRaceErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") ||
		strings.Contains(msg, "database is locked")
}

func (s *SQLiteStore) logInputsOnce(ctx context.Context, runID string, inputs []model.DatasetInput) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	writeV03 := datasetsV03WritesEnabled()

	for _, inp := range inputs {
		ds := inp.Dataset

		// v1.2 + v2.1 primary path: ensure a datasets_v2 row exists and
		// link it through dataset_inputs_v2.
		datasetID, err := mirrorIntoDatasetsV2Returning(ctx, tx, runID, ds.Name, ds.Digest)
		if err != nil {
			return fmt.Errorf("mirror to datasets_v2: %w", err)
		}
		tagsJSON, err := encodeTagsJSON(inp.Tags)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO dataset_inputs_v2(run_id, dataset_id, tags_json)
			VALUES (?, ?, ?)
		`, runID, datasetID, tagsJSON); err != nil {
			return fmt.Errorf("insert dataset_input_v2: %w", err)
		}

		// MLflow client compat: source_type / source / schema / profile
		// are part of the wire shape on `runs/get`. The v1.2 datasets_v2
		// schema doesn't carry them, so we keep upserting into the
		// v0.3 `datasets` metadata cache — it's a thin (name, digest, …)
		// table with no run-linkage cost. GetRunDatasets joins the
		// primary path to this table to recover the metadata fields.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO datasets(name, digest, source_type, source, schema, profile)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(name, digest) DO UPDATE SET
			  source_type = COALESCE(excluded.source_type, source_type),
			  source      = COALESCE(excluded.source,      source),
			  schema      = COALESCE(excluded.schema,      schema),
			  profile     = COALESCE(excluded.profile,     profile)
		`, ds.Name, ds.Digest, nilIfEmpty(ds.SourceType), nilIfEmpty(ds.Source),
			nilIfEmpty(ds.Schema), nilIfEmpty(ds.Profile)); err != nil {
			return fmt.Errorf("upsert dataset metadata: %w", err)
		}

		// v0.3 link table writes — opt-in via LITEMLFLOW_ENABLE_DATASETS_V03_WRITES.
		// Kept for external tools that query the legacy dataset_inputs link
		// table directly. Removal scheduled for v3.0 alongside the v1 sunset.
		if writeV03 {
			res, err := tx.ExecContext(ctx, `
				INSERT INTO dataset_inputs(run_id, name, digest) VALUES (?, ?, ?)
			`, runID, ds.Name, ds.Digest)
			if err != nil {
				return fmt.Errorf("insert dataset_input (v0.3): %w", err)
			}
			inputID, err := res.LastInsertId()
			if err != nil {
				return err
			}
			for _, tag := range inp.Tags {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO dataset_input_tags(dataset_input_id, key, value) VALUES (?, ?, ?)
					ON CONFLICT(dataset_input_id, key) DO UPDATE SET value = excluded.value
				`, inputID, tag.Key, tag.Value); err != nil {
					return fmt.Errorf("insert dataset_input_tag (v0.3): %w", err)
				}
			}
		}
	}
	return tx.Commit()
}

// encodeTagsJSON serializes the per-input tag list for storage in
// dataset_inputs_v2.tags_json. Returns "[]" when there are no tags so
// downstream readers can rely on a non-NULL parseable column.
func encodeTagsJSON(tags []model.KV) (string, error) {
	if len(tags) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(tags)
	if err != nil {
		return "", fmt.Errorf("encode dataset input tags: %w", err)
	}
	return string(b), nil
}

// datasetsV03WritesEnabled reports whether the operator opted IN to
// continued v0.3 table writes via env. v2.1 T4.17 flipped the default
// — the v1.2 surface (datasets_v2 + dataset_inputs_v2) is the primary
// path, and the v0.3 tables are write-only for external-tool compat.
//
// The previous LITEMLFLOW_DISABLE_DATASETS_V03_MIRROR / _V03_TO_V2_MIRROR
// envs targeted the OUTBOUND mirror, which no longer exists — the
// datasets_v2 write is now unconditional. Honoured for one minor as
// no-op so existing operator configs don't break.
func datasetsV03WritesEnabled() bool {
	if v := os.Getenv("LITEMLFLOW_ENABLE_DATASETS_V03_WRITES"); v == "1" || v == "true" {
		return true
	}
	return false
}

// mirrorIntoDatasetsV2Returning ensures a datasets_v2 row exists for
// (workspace, name, content_hash) and returns its id. Idempotent.
//
// Why a free-function: it runs inside the LogInputs transaction so the
// mirror is atomic with the dataset_inputs insert.
//
// Concurrency: two MlflowClient.log_input calls with identical (workspace,
// name, digest) executing in separate transactions can race in the
// "existence check passes → MAX(version) → INSERT" window. The losing
// transaction would then hit the UNIQUE(workspace_id, name, version)
// constraint. We use a SAVEPOINT around the INSERT and retry on
// constraint failure: after rollback-to-savepoint the existence check
// will see the peer's row and return success.
//
// We bound the retry loop to 3 attempts so a misbehaving constraint
// can't loop forever; in practice 1-2 attempts is the worst case.
func mirrorIntoDatasetsV2Returning(ctx context.Context, tx *sql.Tx, runID, name, digest string) (int64, error) {
	// Resolve the run's workspace via experiments.
	var workspace string
	err := tx.QueryRowContext(ctx, `
		SELECT e.workspace_id
		FROM runs r JOIN experiments e ON e.id = r.experiment_id
		WHERE r.id = ?
	`, runID).Scan(&workspace)
	if err != nil {
		return 0, err
	}
	if workspace == "" {
		workspace = "default"
	}

	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		// Existence check (re-run on retry — peer may have inserted).
		var existing int64
		err := tx.QueryRowContext(ctx, `
			SELECT id FROM datasets_v2
			WHERE workspace_id = ? AND name = ? AND content_hash = ?
		`, workspace, name, digest).Scan(&existing)
		if err == nil {
			return existing, nil // peer mirrored already (or we did on the previous attempt)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}

		// SAVEPOINT so a UNIQUE constraint failure doesn't poison the
		// outer LogInputs transaction.
		if _, err := tx.ExecContext(ctx, "SAVEPOINT lmf_mirror"); err != nil {
			return 0, err
		}

		var maxVer sql.NullInt64
		if err := tx.QueryRowContext(ctx,
			`SELECT MAX(version) FROM datasets_v2 WHERE workspace_id = ? AND name = ?`,
			workspace, name,
		).Scan(&maxVer); err != nil {
			_, _ = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT lmf_mirror")
			return 0, err
		}

		res, err := tx.ExecContext(ctx, `
			INSERT INTO datasets_v2(name, version, content_hash, size_bytes,
			                        workspace_id, created_at, lifecycle_stage)
			VALUES (?, ?, ?, 0, ?, ?, 'active')
		`, name, maxVer.Int64+1, digest, workspace, time.Now().UnixMilli())
		if err == nil {
			id, idErr := res.LastInsertId()
			if idErr != nil {
				_, _ = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT lmf_mirror")
				return 0, idErr
			}
			_, _ = tx.ExecContext(ctx, "RELEASE SAVEPOINT lmf_mirror")
			return id, nil
		}

		// Roll back the savepoint so the outer txn stays usable.
		_, _ = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT lmf_mirror")
		if !isUniqueConstraintErr(err) {
			return 0, err
		}
		// fall through to next attempt — peer's row will be visible
	}
	// Three constraint failures in a row means the contract is broken;
	// surface that rather than loop forever.
	return 0, fmt.Errorf("mirror_to_datasets_v2: UNIQUE constraint contention exhausted retries (%d)", maxAttempts)
}

// isUniqueConstraintErr returns true if err is a SQLite UNIQUE failure.
// We match the error message rather than a typed code because
// modernc.org/sqlite doesn't surface SQLite extended error codes through
// database/sql. The string "UNIQUE constraint failed" is documented and
// stable across SQLite versions.
func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "UNIQUE constraint failed") ||
		strings.Contains(err.Error(), "constraint failed: UNIQUE")
}

// GetRunDatasets returns all dataset inputs linked to a run.
//
// v2.1 reads from BOTH paths and deduplicates by (name, digest) so:
//   - Legacy rows logged before v2.1 (only in dataset_inputs) still surface.
//   - New rows logged by v2.1+ writers (only in dataset_inputs_v2) surface.
//   - Operators who opted in to v0.3 writes (LITEMLFLOW_ENABLE_DATASETS_V03_WRITES=1)
//     see each input exactly once.
//
// MLflow-compat metadata (source_type, source, schema, profile) is read
// from the always-on `datasets` table via LEFT JOIN — v1.2 datasets_v2
// does not carry these fields. Missing rows degrade to empty strings.
func (s *SQLiteStore) GetRunDatasets(ctx context.Context, runID string) ([]model.DatasetInput, error) {
	// Primary: v2.1 link table joined to datasets_v2 (+ metadata cache).
	rowsNew, err := s.db.QueryContext(ctx, `
		SELECT di2.id, d2.name, d2.content_hash, di2.tags_json,
		       COALESCE(d.source_type,''), COALESCE(d.source,''),
		       COALESCE(d.schema,''), COALESCE(d.profile,'')
		FROM dataset_inputs_v2 di2
		JOIN datasets_v2 d2 ON d2.id = di2.dataset_id
		LEFT JOIN datasets d ON d.name = d2.name AND d.digest = d2.content_hash
		WHERE di2.run_id = ?
		ORDER BY di2.id ASC
	`, runID)
	if err != nil {
		return nil, err
	}
	defer rowsNew.Close()

	seen := map[string]bool{} // key = name|digest
	var inputs []model.DatasetInput
	for rowsNew.Next() {
		var (
			id          int64
			name        string
			contentHash string
			tagsJSON    string
			srcType     string
			src         string
			schema      string
			profile     string
		)
		if err := rowsNew.Scan(&id, &name, &contentHash, &tagsJSON,
			&srcType, &src, &schema, &profile); err != nil {
			return nil, err
		}
		di := model.DatasetInput{Dataset: model.Dataset{
			Name: name, Digest: contentHash,
			SourceType: srcType, Source: src, Schema: schema, Profile: profile,
		}}
		if tagsJSON != "" && tagsJSON != "[]" {
			if err := json.Unmarshal([]byte(tagsJSON), &di.Tags); err != nil {
				return nil, fmt.Errorf("decode dataset input tags (id=%d): %w", id, err)
			}
			// Sort by key so v2.1-path rows match the v0.3-path
			// (ORDER BY key) ordering — wire-shape clients sometimes
			// assert order. See independent-review H3 for v2.1-rc1.
			sort.Slice(di.Tags, func(i, j int) bool { return di.Tags[i].Key < di.Tags[j].Key })
		}
		inputs = append(inputs, di)
		seen[name+"|"+contentHash] = true
	}
	if err := rowsNew.Err(); err != nil {
		return nil, err
	}

	// Legacy path: rows from v0.3 dataset_inputs (still present for
	// historical runs and opt-in v0.3 writes). Skip any (name, digest)
	// already returned from the primary path.
	rowsOld, err := s.db.QueryContext(ctx, `
		SELECT di.id, d.name, d.digest,
		       COALESCE(d.source_type,''), COALESCE(d.source,''),
		       COALESCE(d.schema,''), COALESCE(d.profile,'')
		FROM dataset_inputs di
		JOIN datasets d ON d.name = di.name AND d.digest = di.digest
		WHERE di.run_id = ?
		ORDER BY di.id ASC
	`, runID)
	if err != nil {
		return nil, err
	}
	defer rowsOld.Close()

	var legacyIDs []int64
	var legacyIdx []int // positions in `inputs` of newly appended legacy rows
	for rowsOld.Next() {
		var id int64
		var di model.DatasetInput
		if err := rowsOld.Scan(&id, &di.Dataset.Name, &di.Dataset.Digest,
			&di.Dataset.SourceType, &di.Dataset.Source,
			&di.Dataset.Schema, &di.Dataset.Profile); err != nil {
			return nil, err
		}
		if seen[di.Dataset.Name+"|"+di.Dataset.Digest] {
			continue
		}
		inputs = append(inputs, di)
		legacyIDs = append(legacyIDs, id)
		legacyIdx = append(legacyIdx, len(inputs)-1)
	}
	if err := rowsOld.Err(); err != nil {
		return nil, err
	}

	// Load legacy tags from dataset_input_tags for the legacy rows we kept.
	for k, id := range legacyIDs {
		tagRows, err := s.db.QueryContext(ctx, `
			SELECT key, value FROM dataset_input_tags WHERE dataset_input_id = ? ORDER BY key
		`, id)
		if err != nil {
			return nil, err
		}
		for tagRows.Next() {
			var kv model.KV
			if err := tagRows.Scan(&kv.Key, &kv.Value); err != nil {
				_ = tagRows.Close()
				return nil, err
			}
			inputs[legacyIdx[k]].Tags = append(inputs[legacyIdx[k]].Tags, kv)
		}
		_ = tagRows.Close()
		if err := tagRows.Err(); err != nil {
			return nil, err
		}
	}
	return inputs, nil
}

// ----- helpers -----

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func assertRunExists(ctx context.Context, q dbtx, runID string) error {
	var n int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM runs WHERE id = ?`, runID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// isUniqueViolation tests whether err is a SQLite UNIQUE constraint violation.
// modernc.org/sqlite returns errors whose message contains the SQLite error
// text; we detect the canonical phrase rather than relying on driver-specific
// error codes.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "PRIMARY KEY")
}

// isFKViolation tests for SQLite FOREIGN KEY constraint violation.
func isFKViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "FOREIGN KEY constraint failed")
}
