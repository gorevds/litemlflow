package store_test

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/gorevds/litemlflow/internal/model"
	"github.com/gorevds/litemlflow/internal/store"
)

func TestSearchRunsFilterGrammar(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := context.Background()
	exp, err := s.CreateExperiment(ctx, &model.Experiment{Name: "f"})
	if err != nil {
		t.Fatal(err)
	}
	add := func(id, name string, start int64, b store.RunBatch) {
		t.Helper()
		if err := s.CreateRun(ctx, &model.Run{ID: id, Name: name, ExperimentID: exp, StartTime: start}); err != nil {
			t.Fatal(err)
		}
		if err := s.LogBatch(ctx, id, b); err != nil {
			t.Fatal(err)
		}
	}
	add("a", "alpha", 100, store.RunBatch{
		Metrics: []model.Metric{{Key: "acc", Value: 0.1, Timestamp: 1}, {Key: "acc", Value: 0.9, Timestamp: 2}, {Key: "f1 (macro)", Value: 1, Timestamp: 1}},
		Params:  []model.Param{{Key: "lr", Value: "9"}, {Key: "expr", Value: "x >= 1 AND y"}, {Key: "my key", Value: "v"}},
		Tags:    []model.KV{{Key: "who", Value: "it's"}},
	})
	add("b", "beta", 200, store.RunBatch{
		Metrics: []model.Metric{{Key: "acc", Value: 0.5, Timestamp: 1}},
		Params:  []model.Param{{Key: "lr", Value: "10"}, {Key: "expr", Value: "a IN (b)"}},
	})
	add("c", "", 300, store.RunBatch{Params: []model.Param{{Key: "lr", Value: "auto"}}})

	for _, tc := range []struct{ filter, want string }{
		{"", "abc"},
		{"metrics.acc > 0.6", "a"},
		{"metrics.acc>0.6", "a"},
		{"metric.acc BETWEEN 0.4 AND 0.6 and params.lr = '10'", "b"},
		{"metrics.`f1 (macro)` = 1", "a"},
		{"metrics.f1 (macro) = 1", "a"},
		// Operators and keywords inside quoted values are data.
		{"params.expr = 'x >= 1 AND y'", "a"},
		{`params.expr = "x >= 1 AND y"`, "a"},
		{"params.expr = 'a IN (b)'", "b"},
		{"tags.who = 'it''s'", "a"},
		{`tags.who = "it's"`, "a"},
		{"params.`my key` = 'v'", "a"},
		{`params."my key" = 'v'`, "a"},
		// Ordering on params is numeric and skips non-numbers.
		{"params.lr > 9.5", "b"},
		{"params.lr BETWEEN 1 AND 9", "a"},
		{"run_name = 'alpha'", "a"},
		{"attr.run_name ILIKE 'ALPHA'", "a"},
		{"attributes.`run name` LIKE '%a'", "ab"},
		{"attributes.run_name != 'alpha'", "bc"},
		{"attributes.start_time >= 200", "bc"},
		{"attributes.run_id IN('a', 'c')", "ac"},
		{"attributes.run_id NOT IN ('a')", "bc"},
		{"status = RUNNING AND metrics.acc < 0.6", "b"},
	} {
		res, err := s.SearchRuns(ctx, store.SearchOptions{ExperimentIDs: []int64{exp}, Filter: tc.filter})
		if err != nil {
			t.Errorf("%s: %v", tc.filter, err)
			continue
		}
		var ids []string
		for _, r := range res.Items {
			ids = append(ids, r.ID)
		}
		sort.Strings(ids)
		if got := strings.Join(ids, ""); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.filter, got, tc.want)
		}
	}

	for _, f := range []string{
		"metrics.acc", "= 1", "metrics.acc >", "metrics. > 1", "params.lr = '1' OR params.lr = '2'",
		"params.lr = '1' junk", "params.lr = 'open", "params.lr = '1' AND", "attributes.run_id IN ()",
		"attributes.run_id IN ('a'", "metrics.acc LIKE 'x'", "attributes.start_time > yesterday", "nope.x = 1",
		"metrics.acc BETWEEN 1",
	} {
		if _, err := s.SearchRuns(ctx, store.SearchOptions{ExperimentIDs: []int64{exp}, Filter: f}); !errors.Is(err, store.ErrInvalidFilter) {
			t.Errorf("%s: want ErrInvalidFilter, got %v", f, err)
		}
	}

	res, err := s.SearchRuns(ctx, store.SearchOptions{ExperimentIDs: []int64{exp}, OrderBy: []string{"metrics.`f1 (macro)` DESC", "attributes.`run name`"}})
	if err != nil || len(res.Items) != 3 || res.Items[0].ID != "a" {
		t.Errorf("quoted order_by: %v %v", res.Items, err)
	}
}

func TestSearchExperimentsAndRegistryFilters(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := context.Background()
	for _, e := range []*model.Experiment{
		{Name: "it's  spaced", Tags: []model.KV{{Key: "team", Value: "x"}}},
		{Name: "other"},
	} {
		if _, err := s.CreateExperiment(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	for f, want := range map[string]int{
		"name = 'it''s  spaced'":               1,
		"name='other'":                         1,
		"tags.team = 'x'":                      1,
		"tags.team = 'x' AND name LIKE 'ot%'":  0,
		"attribute.name ILIKE 'OTH%'":          1,
		"creation_time > 0 AND name = 'other'": 1,
	} {
		res, err := s.SearchExperiments(ctx, store.SearchOptions{Filter: f})
		if err != nil || len(res.Items) != want {
			t.Errorf("experiments %q: got %d (%v), want %d", f, len(res.Items), err, want)
		}
	}

	newRegisteredModel(t, s, "my  model")
	newRegisteredModel(t, s, "m2")
	for _, src := range []string{"s3://a", "s3://b"} {
		if _, err := s.CreateModelVersion(ctx, "", &model.ModelVersion{Name: "m2", Source: src, RunID: "run" + src[5:]}); err != nil {
			t.Fatal(err)
		}
	}
	for f, want := range map[string]int{
		"name='my  model'": 1,
		"name = 'm2' AND tag.`mlflow.prompt.is_prompt` != 'true'": 1,
		"tag.`mlflow.prompt.is_prompt` != 'true'":                 2,
		"tags.`mlflow.prompt.is_prompt` = 'true'":                 0,
	} {
		res, err := s.SearchRegisteredModels(ctx, "", f, 0, "")
		if err != nil || len(res.Items) != want {
			t.Errorf("models %q: got %d (%v), want %d", f, len(res.Items), err, want)
		}
	}
	for f, want := range map[string]int{
		"name='m2'":                            2,
		"run_id IN ('runa','zzz')":             1,
		"version_number > 1":                   1,
		"source_path = 's3://a' AND name='m2'": 1,
	} {
		res, err := s.SearchModelVersions(ctx, "", f, 0, "")
		if err != nil || len(res.Items) != want {
			t.Errorf("versions %q: got %d (%v), want %d", f, len(res.Items), err, want)
		}
	}
}
