package store

import (
	"context"
	"database/sql"
	"strings"

	"github.com/gorevds/litemlflow/internal/model"
)

// RunData is everything hanging off a run except traces and artifacts.
type RunData struct {
	Metrics  []model.Metric // latest observation per key
	Params   []model.Param
	Tags     []model.KV
	Datasets []model.DatasetInput
}

// GetRunsData loads RunData for many runs with a constant number of queries
// per tagBatchSize runs. Every requested ID is present in the result.
func (s *SQLiteStore) GetRunsData(ctx context.Context, runIDs []string) (map[string]*RunData, error) {
	out := make(map[string]*RunData, len(runIDs))
	for _, id := range runIDs {
		out[id] = &RunData{}
	}
	for start := 0; start < len(runIDs); start += tagBatchSize {
		ids := runIDs[start:min(start+tagBatchSize, len(runIDs))]
		if err := s.loadRunsData(ctx, ids, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *SQLiteStore) loadRunsData(ctx context.Context, ids []string, out map[string]*RunData) error {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	in := "(" + strings.TrimRight(strings.Repeat("?,", len(ids)), ",") + ")"
	each := func(q string, args []any, scan func(*sql.Rows) error) error {
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	var id string
	if err := each(`SELECT run_id, key, value, timestamp, step FROM metrics_latest WHERE run_id IN `+in+` ORDER BY run_id, key`, args,
		func(r *sql.Rows) error {
			var m model.Metric
			err := r.Scan(&id, &m.Key, &m.Value, &m.Timestamp, &m.Step)
			if err == nil {
				out[id].Metrics = append(out[id].Metrics, m)
			}
			return err
		}); err != nil {
		return err
	}
	if err := each(`SELECT run_id, key, value FROM params WHERE run_id IN `+in+` ORDER BY run_id, key`, args,
		func(r *sql.Rows) error {
			var p model.Param
			err := r.Scan(&id, &p.Key, &p.Value)
			if err == nil {
				out[id].Params = append(out[id].Params, p)
			}
			return err
		}); err != nil {
		return err
	}
	if err := each(`SELECT run_id, key, value FROM tags WHERE run_id IN `+in+` ORDER BY run_id, key`, args,
		func(r *sql.Rows) error {
			var t model.KV
			err := r.Scan(&id, &t.Key, &t.Value)
			if err == nil {
				out[id].Tags = append(out[id].Tags, t)
			}
			return err
		}); err != nil {
		return err
	}
	// Few runs log datasets; resolve the full record only for those that do.
	var withDatasets []string
	if err := each(`SELECT run_id FROM dataset_inputs_v2 WHERE run_id IN `+in+
		` UNION SELECT run_id FROM dataset_inputs WHERE run_id IN `+in, append(append([]any{}, args...), args...),
		func(r *sql.Rows) error {
			err := r.Scan(&id)
			withDatasets = append(withDatasets, id)
			return err
		}); err != nil {
		return err
	}
	for _, id := range withDatasets {
		ds, err := s.GetRunDatasets(ctx, id)
		if err != nil {
			return err
		}
		out[id].Datasets = ds
	}
	return nil
}
