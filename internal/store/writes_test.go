package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/gorevds/litemlflow/internal/model"
	"github.com/gorevds/litemlflow/internal/store"
)

func TestLogBatchIsAtomic(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := context.Background()
	exp, err := s.CreateExperiment(ctx, &model.Experiment{Name: "b"})
	if err != nil {
		t.Fatal(err)
	}
	mustRun(t, s, exp, "r")
	if err := s.LogParam(ctx, "r", model.Param{Key: "p", Value: "1"}); err != nil {
		t.Fatal(err)
	}
	err = s.LogBatch(ctx, "r", store.RunBatch{
		Metrics: []model.Metric{{Key: "m", Value: 1}},
		Tags:    []model.KV{{Key: "t", Value: "1"}},
		Params:  []model.Param{{Key: "new", Value: "1"}, {Key: "p", Value: "2"}},
	})
	if !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("want ErrAlreadyExists, got %v", err)
	}
	data, err := s.GetRunsData(ctx, []string{"r"})
	if err != nil {
		t.Fatal(err)
	}
	if d := data["r"]; len(d.Metrics) != 0 || len(d.Tags) != 0 || len(d.Params) != 1 {
		t.Errorf("failed batch left partial data: %+v", d)
	}
	if err := s.LogBatch(ctx, "missing", store.RunBatch{}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing run: want ErrNotFound, got %v", err)
	}
}

func TestRunNameAndTagStayInSync(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := context.Background()
	exp, err := s.CreateExperiment(ctx, &model.Experiment{Name: "n"})
	if err != nil {
		t.Fatal(err)
	}
	r := &model.Run{ID: "r", ExperimentID: exp}
	if err := s.CreateRunWithTags(ctx, r, []model.KV{{Key: "mlflow.runName", Value: "first"}}); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		got, err := s.GetRun(ctx, "r")
		if err != nil {
			t.Fatal(err)
		}
		tags, err := s.GetTags(ctx, "r")
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != want || len(tags) != 1 || tags[0].Value != want {
			t.Errorf("name %q, tags %v; want both %q", got.Name, tags, want)
		}
	}
	check("first")
	second := "second"
	if err := s.UpdateRun(ctx, "r", nil, nil, &second); err != nil {
		t.Fatal(err)
	}
	check("second")
	if err := s.SetTag(ctx, "r", model.KV{Key: "mlflow.runName", Value: "third"}); err != nil {
		t.Fatal(err)
	}
	check("third")
}

func TestTracesOutOfOrderAndScoped(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := context.Background()
	if err := s.CreateWorkspace(ctx, &model.Workspace{ID: "ws-b", Name: "b"}); err != nil {
		t.Fatal(err)
	}
	end := int64(50)
	// OTel exporters send the child first: it ends first.
	for _, sp := range []model.Span{
		{ID: "kid", TraceID: "t1", ParentID: "root", Name: "llm_call", StartTimeNS: 20, StatusCode: "ERROR"},
		{ID: "root", TraceID: "t1", Name: "agent", StartTimeNS: 10, EndTimeNS: &end},
		{ID: "x", TraceID: "t2", Name: "later", StartTimeNS: 30},
		{ID: "y", TraceID: "t3", Name: "foreign", StartTimeNS: 40, WorkspaceID: "ws-b"},
	} {
		if err := s.InsertSpans(ctx, []model.Span{sp}); err != nil {
			t.Fatalf("insert %s: %v", sp.ID, err)
		}
	}
	p1, err := s.ListTraces(ctx, store.TraceListOptions{MaxResults: 1})
	if err != nil || len(p1.Items) != 1 || p1.Items[0].TraceID != "t2" || p1.NextPageToken == "" {
		t.Fatalf("page 1: %+v %v", p1, err)
	}
	p2, err := s.ListTraces(ctx, store.TraceListOptions{MaxResults: 1, PageToken: p1.NextPageToken})
	if err != nil || len(p2.Items) != 1 || p2.NextPageToken != "" {
		t.Fatalf("page 2: %+v %v", p2, err)
	}
	if g := p2.Items[0]; g.TraceID != "t1" || g.Name != "agent" || g.SpanCount != 2 || g.ErrorCount != 1 || g.StartTimeNS != 10 {
		t.Errorf("summary = %+v", g)
	}
	for q, want := range map[string]int{"llm_": 1, "%": 0, "t1": 1, "nothing": 0} {
		res, err := s.ListTraces(ctx, store.TraceListOptions{Query: q})
		if err != nil || len(res.Items) != want {
			t.Errorf("query %q: %d traces (%v), want %d", q, len(res.Items), err, want)
		}
	}
	if res, err := s.ListTraces(ctx, store.TraceListOptions{ErrorsOnly: true}); err != nil || len(res.Items) != 1 {
		t.Errorf("errors only: %+v %v", res, err)
	}
	if spans, _ := s.GetSpansByTrace(ctx, "default", "t3"); len(spans) != 0 {
		t.Error("trace of another workspace is readable")
	}
	if err := s.InsertSpans(ctx, []model.Span{{ID: "y", TraceID: "t3", Name: "hijack"}}); !errors.Is(err, store.ErrConflict) {
		t.Errorf("cross-workspace overwrite: want ErrConflict, got %v", err)
	}
}
