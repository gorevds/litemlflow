// Package migrator provides the MLflow → LiteMLflow migration importer.
//
// It calls the MLflow REST API (source) and writes directly into a LiteMLflow
// store (target), with no LiteMLflow HTTP server involved.  All writes are
// idempotent: interrupted imports can be resumed by re-running the command.
package migrator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gorevds/litemlflow/internal/artifact"
	"github.com/gorevds/litemlflow/internal/model"
	"github.com/gorevds/litemlflow/internal/store"
)

// Filter controls which lifecycle stages to import.
type Filter int

const (
	// FilterActive imports only active experiments/runs (default).
	FilterActive Filter = iota
	// FilterDeleted imports only deleted experiments/runs.
	FilterDeleted
	// FilterAll imports all lifecycle stages.
	FilterAll
)

// Stats accumulates import counters.
type Stats struct {
	Experiments int
	Runs        int
	Metrics     int
	Params      int
	Tags        int
	Artifacts   int
	// Skipped counts incomplete runs. Run returns an error if any were skipped.
	Skipped int
	Elapsed time.Duration
}

// MLflowImporter copies experiments, runs, metrics, params, tags, and
// artifacts from a running MLflow tracking server into a LiteMLflow store.
type MLflowImporter struct {
	// SourceURL is the base URL of the MLflow tracking server, e.g. "http://localhost:5000".
	SourceURL string
	// Workspace is the LiteMLflow workspace to import into (default "default").
	Workspace string
	// DryRun enumerates but does not write.
	DryRun bool
	// Include controls which lifecycle stages are imported.
	Include Filter
	// HTTP is the client used to call the MLflow API.  Defaults to http.DefaultClient.
	HTTP *http.Client
	// Store is the destination LiteMLflow store.
	Store store.Store
	// ArtifactStore is the destination artifact backend.
	ArtifactStore artifact.Store
	// OnProgress is called periodically with a human-readable stage label and
	// cumulative entity count.  May be nil.
	OnProgress func(stage string, n int)

	// checkpointPath is populated from the data-dir argument to Run.
	checkpointPath        string
	legacyPath            string
	AdoptLegacyCheckpoint bool
	// imported is the set of run IDs already written (loaded from checkpoint).
	imported map[string]bool
	// importedExps maps source experiment ID → local experiment ID for
	// experiments created by a previous (interrupted) run.
	importedExps map[string]int64
}

// Each source and target workspace has an independent checkpoint.
type checkpoint struct {
	ImportedRunIDs []string `json:"imported_run_ids"`
	// Experiments maps source experiment ID → local experiment ID so a
	// resumed import reuses the experiment it created instead of hitting a
	// name collision and creating an "-imported-<ts>" duplicate.
	Experiments map[string]int64 `json:"experiments,omitempty"`
}

// Run executes the full import and returns aggregate statistics.
func (m *MLflowImporter) Run(ctx context.Context) (Stats, error) {
	start := time.Now()

	if m.HTTP == nil {
		m.HTTP = &http.Client{Timeout: 60 * time.Second}
	}
	if m.Workspace == "" {
		m.Workspace = "default"
	}

	// Probe the MLflow server and get its version.
	version, err := m.probeMLflow(ctx)
	if err != nil {
		return Stats{}, fmt.Errorf("connecting to MLflow at %s: %w", m.SourceURL, err)
	}
	m.progress("connect", 0)
	fmt.Printf("[import] connecting to %s ... ok (mlflow %s)\n", m.SourceURL, version)

	// Load checkpoint (idempotent resume).
	if err := m.loadCheckpoint(); err != nil {
		return Stats{}, fmt.Errorf("load checkpoint: %w", err)
	}

	// Enumerate all experiments.
	experiments, err := m.listExperiments(ctx)
	if err != nil {
		return Stats{}, fmt.Errorf("list experiments: %w", err)
	}

	// Count total runs for the summary line.
	totalRuns := 0
	runsByExp := make(map[string][]mlflowRun, len(experiments))
	for _, exp := range experiments {
		runs, err := m.listRuns(ctx, exp.ExperimentID)
		if err != nil {
			return Stats{}, fmt.Errorf("list runs for experiment %s: %w", exp.ExperimentID, err)
		}
		// MLflow returns runs newest-first, i.e. nested children before their
		// parent. The mlflow.parentRunId tag is mirrored into the FK column
		// parent_run_id, so a child imported before its parent loses the tag.
		// Import oldest-first so parents exist when children reference them.
		sort.SliceStable(runs, func(i, j int) bool { return runs[i].Info.StartTime < runs[j].Info.StartTime })
		runsByExp[exp.ExperimentID] = runs
		totalRuns += len(runs)
	}
	fmt.Printf("[import] enumerated %d experiments, %d runs\n", len(experiments), totalRuns)

	var stats Stats
	stats.Experiments = 0

	for i, exp := range experiments {
		expStart := time.Now()
		runs := runsByExp[exp.ExperimentID]
		fmt.Printf("[import] importing exp %d/%d: %q ... %d runs ...",
			i+1, len(experiments), exp.Name, len(runs))

		localExpID, err := m.importExperiment(ctx, exp)
		if err != nil {
			return stats, fmt.Errorf("import experiment %q: %w", exp.Name, err)
		}
		stats.Experiments++
		if !m.DryRun {
			if m.importedExps[exp.ExperimentID] != localExpID {
				m.importedExps[exp.ExperimentID] = localExpID
				if err := m.saveCheckpoint(); err != nil {
					return stats, err
				}
			}
			for _, tag := range exp.Tags {
				if err := m.Store.SetExperimentTag(ctx, localExpID, tag.Key, tag.Value); err != nil {
					return stats, fmt.Errorf("experiment %s tag %s: %w", exp.ExperimentID, tag.Key, err)
				}
			}
		}
		for _, run := range runs {
			if m.imported[run.Info.RunID] {
				existing, err := m.Store.GetRun(ctx, run.Info.RunID)
				if err == nil && existing.ExperimentID == localExpID {
					stats.Runs++
					continue
				}
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return stats, err
				}
			}
			rs, err := m.importRun(ctx, localExpID, run)
			if err != nil {
				// Skip-with-log: a single failed run must not abort the whole
				// import. Operators can re-run with the checkpoint intact and
				// only the failed runs will be re-tried.
				fmt.Fprintf(os.Stderr, "[import] error: import run %s: %v (skipping)\n", run.Info.RunID, err)
				stats.Skipped++
				continue
			}
			stats.Runs += rs.Runs
			stats.Metrics += rs.Metrics
			stats.Params += rs.Params
			stats.Tags += rs.Tags
			stats.Artifacts += rs.Artifacts

			if !m.DryRun {
				m.imported[run.Info.RunID] = true
				if err := m.saveCheckpoint(); err != nil {
					return stats, err
				}
			}

			// Progress report every 50 entities.
			total := stats.Runs + stats.Metrics + stats.Params + stats.Tags
			if total%50 == 0 && total > 0 {
				m.progress("importing", total)
			}
		}

		elapsed := time.Since(expStart)
		fmt.Printf(" done in %.1fs\n", elapsed.Seconds())
	}

	stats.Elapsed = time.Since(start)
	if stats.Skipped > 0 {
		return stats, fmt.Errorf("%d runs incomplete; retry the import to resume", stats.Skipped)
	}
	fmt.Printf("[import] complete: %d experiments, %d runs, %d metrics, %d params, %d tags, %d artifacts in %.1fs\n",
		stats.Experiments, stats.Runs, stats.Metrics, stats.Params, stats.Tags, stats.Artifacts,
		stats.Elapsed.Seconds())

	return stats, nil
}

// SetCheckpointDir configures the directory where the checkpoint file is stored.
// Must be called before Run when a data directory is available.
func (m *MLflowImporter) SetCheckpointDir(dataDir string) {
	ws := m.Workspace
	if ws == "" {
		ws = "default"
	}
	scope := sha256.Sum256([]byte(strings.TrimRight(m.SourceURL, "/") + "\x00" + ws))
	m.checkpointPath = filepath.Join(dataDir, fmt.Sprintf(".import-state-%x.json", scope))
	m.legacyPath = filepath.Join(dataDir, ".import-state.json")
}

// --- MLflow JSON shapes ---

type mlflowExperiment struct {
	ExperimentID   string     `json:"experiment_id"`
	Name           string     `json:"name"`
	LifecycleStage string     `json:"lifecycle_stage"`
	Tags           []mlflowKV `json:"tags"`
}

type mlflowKV struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type mlflowRunInfo struct {
	RunID          string `json:"run_id"`
	ExperimentID   string `json:"experiment_id"`
	RunName        string `json:"run_name"`
	Status         string `json:"status"`
	StartTime      int64  `json:"start_time"`
	EndTime        int64  `json:"end_time"`
	LifecycleStage string `json:"lifecycle_stage"`
	UserID         string `json:"user_id"`
	ArtifactURI    string `json:"artifact_uri"`
}

type mlflowRunData struct {
	Metrics []mlflowMetric `json:"metrics"`
	Params  []mlflowKV     `json:"params"`
	Tags    []mlflowKV     `json:"tags"`
}

type mlflowRun struct {
	Info mlflowRunInfo `json:"info"`
	Data mlflowRunData `json:"data"`
}

type mlflowMetric struct {
	Key       string       `json:"key"`
	Value     lenientFloat `json:"value"`
	Timestamp int64        `json:"timestamp"`
	Step      int64        `json:"step"`
}

// lenientFloat accepts the strings "NaN", "Infinity" and "-Infinity", which is
// how MLflow's protobuf-JSON encodes a diverged metric.
type lenientFloat float64

func (f *lenientFloat) UnmarshalJSON(b []byte) error {
	v, err := strconv.ParseFloat(strings.Trim(string(b), `"`), 64)
	if err != nil {
		return fmt.Errorf("metric value %s: %w", b, err)
	}
	*f = lenientFloat(v)
	return nil
}

type mlflowArtifact struct {
	Path     string `json:"path"`
	IsDir    bool   `json:"is_dir"`
	FileSize int64  `json:"file_size"`
}

// --- MLflow API helpers ---

func (m *MLflowImporter) probeMLflow(ctx context.Context) (string, error) {
	// MLflow exposes its version at /version or we can infer from server info.
	// Try /api/2.0/mlflow/experiments/search with max_results=1 to confirm reachability.
	resp, err := m.get(ctx, "/api/2.0/mlflow/experiments/search?max_results=1")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("unexpected status %d: %s", resp.StatusCode, body)
	}
	// Try to get the MLflow version from the server header.
	version := resp.Header.Get("X-Mlflow-Version")
	if version == "" {
		version = "unknown"
	}
	return version, nil
}

func (m *MLflowImporter) listExperiments(ctx context.Context) ([]mlflowExperiment, error) {
	var all []mlflowExperiment
	pageToken := ""
	for {
		u := "/api/2.0/mlflow/experiments/search?max_results=1000"
		if pageToken != "" {
			u += "&page_token=" + url.QueryEscape(pageToken)
		}
		// Include lifecycle filter based on m.Include.
		switch m.Include {
		case FilterDeleted:
			u += "&view_type=DELETED_ONLY"
		case FilterAll:
			u += "&view_type=ALL"
		default:
			u += "&view_type=ACTIVE_ONLY"
		}
		var body struct {
			Experiments   []mlflowExperiment `json:"experiments"`
			NextPageToken string             `json:"next_page_token"`
		}
		if err := m.getJSON(ctx, u, &body); err != nil {
			return nil, fmt.Errorf("decode experiments: %w", err)
		}
		all = append(all, body.Experiments...)
		if body.NextPageToken == "" {
			break
		}
		pageToken = body.NextPageToken
	}
	return all, nil
}

func (m *MLflowImporter) listRuns(ctx context.Context, experimentID string) ([]mlflowRun, error) {
	var all []mlflowRun
	pageToken := ""
	for {
		payload := map[string]any{
			"experiment_ids": []string{experimentID},
			"max_results":    1000,
		}
		switch m.Include {
		case FilterDeleted:
			payload["run_view_type"] = "DELETED_ONLY"
		case FilterAll:
			payload["run_view_type"] = "ALL"
		default:
			payload["run_view_type"] = "ACTIVE_ONLY"
		}
		if pageToken != "" {
			payload["page_token"] = pageToken
		}
		var body struct {
			Runs          []mlflowRun `json:"runs"`
			NextPageToken string      `json:"next_page_token"`
		}
		if err := m.post(ctx, "/api/2.0/mlflow/runs/search", payload, &body); err != nil {
			return nil, err
		}
		all = append(all, body.Runs...)
		if body.NextPageToken == "" {
			break
		}
		pageToken = body.NextPageToken
	}
	return all, nil
}

func (m *MLflowImporter) getMetricHistory(ctx context.Context, runID, key string) ([]mlflowMetric, error) {
	var all []mlflowMetric
	pageToken := ""
	for {
		u := fmt.Sprintf("/api/2.0/mlflow/metrics/get-history?run_id=%s&metric_key=%s&max_results=5000",
			url.QueryEscape(runID), url.QueryEscape(key))
		if pageToken != "" {
			u += "&page_token=" + url.QueryEscape(pageToken)
		}
		var body struct {
			Metrics       []mlflowMetric `json:"metrics"`
			NextPageToken string         `json:"next_page_token"`
		}
		if err := m.getJSON(ctx, u, &body); err != nil {
			return nil, fmt.Errorf("metric history for %s/%s: %w", runID, key, err)
		}
		all = append(all, body.Metrics...)
		if body.NextPageToken == "" {
			break
		}
		pageToken = body.NextPageToken
	}
	return all, nil
}

func (m *MLflowImporter) listArtifacts(ctx context.Context, runID, path string) ([]mlflowArtifact, error) {
	query := url.Values{"run_id": {runID}}
	if path != "" {
		query.Set("path", path)
	}
	var files []mlflowArtifact
	for {
		var page struct {
			Files []mlflowArtifact `json:"files"`
			Next  string           `json:"next_page_token"`
		}
		if err := m.getJSON(ctx, "/api/2.0/mlflow/artifacts/list?"+query.Encode(), &page); err != nil {
			return nil, err
		}
		files = append(files, page.Files...)
		if page.Next == "" {
			return files, nil
		}
		query.Set("page_token", page.Next)
	}
}

// listArtifactsRecursive returns leaf paths relative to the run's artifact root.
func (m *MLflowImporter) listArtifactsRecursive(ctx context.Context, runID, dir string) ([]mlflowArtifact, error) {
	entries, err := m.listArtifacts(ctx, runID, dir)
	if err != nil {
		return nil, err
	}
	var files []mlflowArtifact
	for _, entry := range entries {
		if !entry.IsDir {
			files = append(files, entry)
			continue
		}
		children, err := m.listArtifactsRecursive(ctx, runID, entry.Path)
		if err != nil {
			return nil, err
		}
		files = append(files, children...)
	}
	return files, nil
}

// Resolve local or remote MLflow artifact roots on the tracking server. LiteMLflow
// and older sources without an artifact URI use the run-ID proxy layout.
func (m *MLflowImporter) downloadArtifact(ctx context.Context, info mlflowRunInfo, path string) (io.ReadCloser, error) {
	endpoint := "/get-artifact?" + url.Values{"run_id": {info.RunID}, "path": {path}}.Encode()
	if info.ArtifactURI == "" || info.ArtifactURI == "mlflow-artifacts:/"+info.RunID {
		segments := strings.Split(path, "/")
		for i, segment := range segments {
			segments[i] = url.PathEscape(segment)
		}
		endpoint = "/api/2.0/mlflow-artifacts/artifacts/" + url.PathEscape(info.RunID) + "/" + strings.Join(segments, "/")
	}
	resp, err := m.get(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// --- import helpers ---

// importExperiment creates the target experiment and returns its local ID.
// If the name already exists in the workspace, it is renamed with an
// "-imported-<ts>" suffix to avoid collision (rather than reusing the
// existing experiment, which could mix unrelated data).
func (m *MLflowImporter) importExperiment(ctx context.Context, exp mlflowExperiment) (int64, error) {
	if m.DryRun {
		return 0, nil
	}
	if id, ok := m.importedExps[exp.ExperimentID]; ok {
		if existing, err := m.Store.GetExperiment(ctx, id); err == nil {
			if existing.WorkspaceID != m.Workspace {
				return 0, fmt.Errorf("experiment %d belongs to another workspace", id)
			}
			return id, nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return 0, err
		}
	}

	lifecycle := model.LifecycleActive
	if exp.LifecycleStage == "deleted" {
		lifecycle = model.LifecycleDeleted
	}

	e := &model.Experiment{
		Name:           exp.Name,
		LifecycleStage: lifecycle,
		WorkspaceID:    m.Workspace,
	}

	id, err := m.Store.CreateExperiment(ctx, e)
	if errors.Is(err, store.ErrAlreadyExists) {
		// Name collision: create a disambiguated copy rather than silently
		// merging runs into an unrelated existing experiment.
		ts := time.Now().UnixMilli()
		e.Name = fmt.Sprintf("%s-imported-%d", exp.Name, ts)
		id, err = m.Store.CreateExperiment(ctx, e)
		if err != nil {
			return 0, fmt.Errorf("create experiment %q (renamed): %w", exp.Name, err)
		}
		fmt.Printf("[import] note: experiment %q already exists; importing as %q\n", exp.Name, e.Name)
	}
	if err != nil {
		return 0, err
	}

	return id, nil
}

// importRun copies a single run into the target store and returns partial stats.
func (m *MLflowImporter) importRun(ctx context.Context, localExpID int64, run mlflowRun) (Stats, error) {
	var stats Stats
	stats.Runs = 1

	info := run.Info

	if m.DryRun {
		stats.Params = len(run.Data.Params)
		stats.Tags = len(run.Data.Tags)
		// Can't count metrics without fetching history; approximate from run.Data.Metrics.
		stats.Metrics = len(run.Data.Metrics)
		return stats, nil
	}

	// Map MLflow status to our constants.
	status := mapStatus(info.Status)
	lifecycle := model.LifecycleActive
	if info.LifecycleStage == "deleted" {
		lifecycle = model.LifecycleDeleted
	}

	r := &model.Run{
		ID:             info.RunID,
		ExperimentID:   localExpID,
		Name:           info.RunName,
		Status:         status,
		StartTime:      info.StartTime,
		LifecycleStage: lifecycle,
		UserID:         info.UserID,
		Kind:           model.KindClassic,
	}
	if info.EndTime > 0 {
		et := info.EndTime
		r.EndTime = &et
	}

	if err := m.Store.CreateRun(ctx, r); err != nil {
		if !errors.Is(err, store.ErrAlreadyExists) {
			return stats, fmt.Errorf("create run: %w", err)
		}
		previous, err := m.Store.GetRun(ctx, info.RunID)
		if err != nil {
			return stats, err
		}
		if previous.ExperimentID != localExpID {
			return stats, fmt.Errorf("run %s already belongs to experiment %d", info.RunID, previous.ExperimentID)
		}
	}

	// Params.
	for _, p := range run.Data.Params {
		if err := m.Store.LogParam(ctx, info.RunID, model.Param{Key: p.Key, Value: p.Value}); err != nil {
			return stats, fmt.Errorf("param %q: %w", p.Key, err)
		}
		stats.Params++
	}

	// Tags.
	for _, t := range run.Data.Tags {
		if err := m.Store.SetTag(ctx, info.RunID, model.KV{Key: t.Key, Value: t.Value}); err != nil {
			return stats, fmt.Errorf("tag %q on run %s: %w", t.Key, info.RunID, err)
		}
		stats.Tags++
	}

	// Metric history — fetch full history for each key.
	metricKeys := collectMetricKeys(run.Data.Metrics)
	for _, key := range metricKeys {
		history, err := m.getMetricHistory(ctx, info.RunID, key)
		if err != nil {
			return stats, fmt.Errorf("metric history %q on run %s: %w", key, info.RunID, err)
		}
		batch := make([]model.Metric, 0, len(history))
		skipped := 0
		for _, h := range history {
			v := float64(h.Value)
			if math.IsNaN(v) || math.IsInf(v, 0) {
				skipped++ // the target store keeps finite values only
				continue
			}
			batch = append(batch, model.Metric{
				Key:       h.Key,
				Value:     v,
				Timestamp: h.Timestamp,
				Step:      h.Step,
			})
		}
		if skipped > 0 {
			fmt.Printf("[import] note: run %s: skipped %d non-finite value(s) of metric %q\n", info.RunID, skipped, key)
		}
		if err := m.Store.LogMetrics(ctx, info.RunID, batch); err != nil {
			return stats, fmt.Errorf("log metrics %q on run %s: %w", key, info.RunID, err)
		}
		stats.Metrics += len(batch)
	}

	// Artifacts.
	artFiles, err := m.listArtifactsRecursive(ctx, info.RunID, "")
	if err != nil {
		return stats, fmt.Errorf("list artifacts for run %s: %w", info.RunID, err)
	}
	for _, af := range artFiles {
		if err := m.importArtifact(ctx, info, af.Path); err != nil {
			return stats, fmt.Errorf("artifact %q on run %s: %w", af.Path, info.RunID, err)
		}
		stats.Artifacts++
	}

	// Update run status / end_time now that all data is written.
	if err := m.Store.UpdateRun(ctx, info.RunID, &status, r.EndTime, nil); err != nil {
		return stats, fmt.Errorf("update run %s: %w", info.RunID, err)
	}

	return stats, nil
}

func (m *MLflowImporter) importArtifact(ctx context.Context, info mlflowRunInfo, path string) error {
	if m.ArtifactStore == nil {
		return errors.New("missing target artifact store")
	}
	rc, err := m.downloadArtifact(ctx, info, path)
	if err != nil {
		return err
	}
	defer rc.Close()
	return m.ArtifactStore.Upload(info.RunID, path, rc, 0)
}

// --- checkpoint helpers ---

func (m *MLflowImporter) loadCheckpoint() error {
	m.imported = make(map[string]bool)
	m.importedExps = make(map[string]int64)
	if m.checkpointPath == "" || m.DryRun {
		return nil
	}
	data, err := os.ReadFile(m.checkpointPath)
	legacy := false
	if errors.Is(err, os.ErrNotExist) {
		// Claim the legacy file atomically. A crash before the first scoped checkpoint
		// can resume from the claimed file without binding it to a second source.
		claimed := m.checkpointPath + ".legacy"
		data, err = os.ReadFile(claimed)
		if errors.Is(err, os.ErrNotExist) {
			if _, err = os.Stat(m.legacyPath); errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if !m.AdoptLegacyCheckpoint {
				return errors.New("unscoped legacy checkpoint: resume with --adopt-legacy-checkpoint only for its original source and workspace")
			}
			if err = os.Rename(m.legacyPath, claimed); err != nil {
				return err
			}
			data, err = os.ReadFile(claimed)
		}
		legacy = true
	}
	if err != nil {
		return err
	}
	var cp checkpoint
	if err = json.Unmarshal(data, &cp); err != nil {
		return fmt.Errorf("invalid import checkpoint: %w", err)
	}
	if legacy {
		cp.ImportedRunIDs = nil
	} // Earlier versions marked partial runs complete.
	for _, id := range cp.ImportedRunIDs {
		m.imported[id] = true
	}
	for src, local := range cp.Experiments {
		m.importedExps[src] = local
	}
	if len(m.imported) > 0 {
		fmt.Printf("[import] resuming: %d runs already imported\n", len(m.imported))
	}
	return nil
}

func (m *MLflowImporter) saveCheckpoint() error {
	if m.checkpointPath == "" {
		return nil
	}
	ids := make([]string, 0, len(m.imported))
	for id := range m.imported {
		ids = append(ids, id)
	}
	cp := checkpoint{ImportedRunIDs: ids, Experiments: m.importedExps}
	data, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.checkpointPath + ".part"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.checkpointPath)
}

// --- HTTP helpers ---

// getJSON GETs path and decodes the JSON body into dst, closing the body
// before returning (callers page in loops; a deferred Close there would hold
// every page's connection open until the whole listing finished).
func (m *MLflowImporter) getJSON(ctx context.Context, path string, dst any) error {
	resp, err := m.get(ctx, path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(dst)
}

func (m *MLflowImporter) get(ctx context.Context, path string) (*http.Response, error) {
	rawURL := strings.TrimRight(m.SourceURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := m.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: status %d: %s", path, resp.StatusCode, body)
	}
	return resp, nil
}

func (m *MLflowImporter) post(ctx context.Context, path string, payload any, dst any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	rawURL := strings.TrimRight(m.SourceURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("POST %s: status %d: %s", path, resp.StatusCode, body)
	}
	if dst != nil {
		return json.NewDecoder(resp.Body).Decode(dst)
	}
	return nil
}

// --- misc helpers ---

func (m *MLflowImporter) progress(stage string, n int) {
	if m.OnProgress != nil {
		m.OnProgress(stage, n)
	}
}

// mapStatus converts an MLflow run status string to a LiteMLflow constant.
func mapStatus(s string) string {
	switch strings.ToUpper(s) {
	case "RUNNING":
		return model.StatusRunning
	case "FINISHED":
		return model.StatusFinished
	case "FAILED":
		return model.StatusFailed
	case "KILLED":
		return model.StatusKilled
	case "SCHEDULED":
		return model.StatusScheduled
	default:
		return model.StatusFinished
	}
}

// collectMetricKeys returns the unique metric keys referenced in a run's
// metric summary list (from the run's Data field).
func collectMetricKeys(metrics []mlflowMetric) []string {
	seen := make(map[string]struct{}, len(metrics))
	var out []string
	for _, m := range metrics {
		if _, ok := seen[m.Key]; !ok {
			seen[m.Key] = struct{}{}
			out = append(out, m.Key)
		}
	}
	return out
}
