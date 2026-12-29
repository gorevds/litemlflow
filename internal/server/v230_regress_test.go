package server_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/gorevds/litemlflow/internal/config"
)

type client struct {
	t  *testing.T
	ts *httptest.Server
}

// do sends body and decodes a JSON object response. hdr is key, value, ...
func (c client) do(method, path, body string, hdr ...string) (int, map[string]any) {
	c.t.Helper()
	st, raw, _ := c.raw(method, path, body, hdr...)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return st, out
}

func (c client) raw(method, path, body string, hdr ...string) (int, []byte, http.Header) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.ts.URL+path, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := c.ts.Client().Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp.StatusCode, raw, resp.Header
}

func (c client) newRun(expName, extra string) (exp, run string) {
	c.t.Helper()
	st, out := c.do("POST", "/api/2.0/mlflow/experiments/create", `{"name":"`+expName+`"}`)
	if st != 200 {
		c.t.Fatalf("create experiment: %d %v", st, out)
	}
	exp = out["experiment_id"].(string)
	st, out = c.do("POST", "/api/2.0/mlflow/runs/create", `{"experiment_id":"`+exp+`"`+extra+`}`)
	if st != 200 {
		c.t.Fatalf("create run: %d %v", st, out)
	}
	return exp, out["run"].(map[string]any)["info"].(map[string]any)["run_id"].(string)
}

func str(s string) *commonpb.AnyValue {
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: s}}
}

func TestOTLPHTTPEncodings(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, config.Config{})
	c := client{t, ts}
	_, run := c.newRun("otlp", "")

	req := &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{{Key: "litemlflow.run_id", Value: str(run)}}},
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
			TraceId: bytes.Repeat([]byte{0xAB}, 16), SpanId: bytes.Repeat([]byte{1}, 8), ParentSpanId: bytes.Repeat([]byte{2}, 8),
			Name: "child-first", StartTimeUnixNano: 10, EndTimeUnixNano: 20,
			Attributes: []*commonpb.KeyValue{
				{Key: "empty", Value: str("")},
				{Key: "list", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.AnyValue{str("a"), str("b")}}}}},
			},
			Events: []*tracepb.Span_Event{{Name: "exception", TimeUnixNano: 15, Attributes: []*commonpb.KeyValue{{Key: "exception.message", Value: str("boom")}}}},
			Status: &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "bad"},
		}}}},
	}}}
	raw, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var zipped bytes.Buffer
	zw := gzip.NewWriter(&zipped)
	_, _ = zw.Write(raw)
	_ = zw.Close()
	st, body, h := c.raw("POST", "/v1/traces", zipped.String(), "Content-Type", "application/x-protobuf", "Content-Encoding", "gzip")
	if st != 200 || h.Get("Content-Type") != "application/x-protobuf" {
		t.Fatalf("protobuf ingest: %d %q %s", st, h.Get("Content-Type"), body)
	}

	// The same trace continues over JSON: upper-case hex, numeric times,
	// run id on the span itself.
	st, out := c.do("POST", "/v1/traces", `{"resourceSpans":[{"scopeSpans":[{"spans":[{
		"traceId":"`+strings.Repeat("AB", 16)+`","spanId":"0202020202020202","name":"root","kind":"SPAN_KIND_SERVER",
		"startTimeUnixNano":5,"endTimeUnixNano":"30",
		"attributes":[{"key":"litemlflow.run_id","value":{"stringValue":"`+run+`"}},{"key":"n","value":{"intValue":7}},
			{"key":"m","value":{"kvlistValue":{"values":[{"key":"k","value":{"boolValue":true}}]}}}]}]}]}]}`)
	if st != 200 {
		t.Fatalf("json ingest: %d %v", st, out)
	}

	st, out = c.do("GET", "/api/v1/traces/"+strings.Repeat("ab", 16), "")
	spans, _ := out["spans"].([]any)
	if st != 200 || len(spans) != 2 {
		t.Fatalf("get trace: %d %v", st, out)
	}
	root, child := spans[0].(map[string]any), spans[1].(map[string]any)
	if got := fmt.Sprintf("%v %v %v %v", root["run_id"] == run, root["span_kind"], root["attributes"].(map[string]any)["n"], root["attributes"].(map[string]any)["m"]); got != "true SERVER 7 map[k:true]" {
		t.Errorf("root span: %s", got)
	}
	attrs := child["attributes"].(map[string]any)
	if attrs["empty"] != "" || fmt.Sprint(attrs["list"]) != "[a b]" {
		t.Errorf("child attributes: %v", attrs)
	}
	ev := child["events"].([]any)[0].(map[string]any)
	if ev["name"] != "exception" || ev["attributes"].(map[string]any)["exception.message"] != "boom" {
		t.Errorf("events: %v", ev)
	}
	st, out = c.do("GET", "/api/v1/traces?errors=1", "")
	if list, _ := out["traces"].([]any); st != 200 || len(list) != 1 || list[0].(map[string]any)["name"] != "root" {
		t.Errorf("list traces: %d %v", st, out)
	}
	for _, bad := range [][]string{{"Content-Type", "application/x-protobuf"}, {"Content-Encoding", "gzip"}, {"Content-Encoding", "br"}} {
		if st, _ := c.do("POST", "/v1/traces", "garbage", bad...); st != 400 {
			t.Errorf("garbage with %v: status %d, want 400", bad, st)
		}
	}
}

func TestArtifactRangeAndFilename(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, config.Config{})
	c := client{t, ts}
	_, run := c.newRun("art", "")
	p := "/api/2.0/mlflow-artifacts/artifacts/" + run + "/" + url.PathEscape(`модель "1".txt`)
	if st, b, _ := c.raw("PUT", p, "0123456789"); st != 200 {
		t.Fatalf("put: %d %s", st, b)
	}
	st, body, h := c.raw("GET", p, "", "Range", "bytes=2-4")
	if st != 206 || string(body) != "234" {
		t.Errorf("range: %d %q", st, body)
	}
	if h.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment; filename*=utf-8''") {
		t.Errorf("headers: %v", h)
	}
}

func TestMemberRoutesDecodeUserID(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, config.Config{})
	c := client{t, ts}
	if st, out := c.do("POST", "/api/v1/workspaces", `{"id":"team","name":"team"}`); st != 201 {
		t.Fatalf("%d %v", st, out)
	}
	st, out := c.do("PUT", "/api/v1/workspaces/team/members/ann%40x.com%2Fy", `{"role":"viewer"}`)
	if st != 200 || out["user_id"] != "ann@x.com/y" {
		t.Errorf("add member: %d %v", st, out)
	}
	if st, _ := c.do("DELETE", "/api/v1/workspaces/team/members/ann%40x.com%2Fy", ""); st != 204 {
		t.Errorf("remove member: %d", st)
	}
	if st, _ := c.do("POST", "/api/v1/workspaces", `{"id":"t2","name":"two"}`); st != 201 {
		t.Fatal("create t2")
	}
}

func TestWebhookEchoIsWorkspaceScoped(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, config.Config{})
	c := client{t, ts}
	c.do("POST", "/api/v1/workspaces", `{"id":"other","name":"other"}`)
	st, out := c.do("POST", "/api/v1/webhooks", `{"name":"echo","url":"lmf://echo","events":"run_finished"}`)
	if st >= 300 {
		t.Fatalf("create webhook: %d %v", st, out)
	}
	id := out["id"]
	if id == nil {
		t.Fatalf("no id in %v", out)
	}
	if st, out := c.do("POST", fmt.Sprintf("/api/v1/webhooks/%v/test", id), ""); st >= 300 {
		t.Fatalf("test webhook: %d %v", st, out)
	}
	_, mine := c.do("GET", "/api/v1/webhooks/echo", "")
	_, theirs := c.do("GET", "/api/v1/webhooks/echo", "", "X-Workspace", "other")
	if len(mine["entries"].([]any)) != 1 || len(theirs["entries"].([]any)) != 0 {
		t.Errorf("mine %v, theirs %v", mine, theirs)
	}
}

func TestSearchFindsPromptsAndEscapesURL(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, config.Config{})
	c := client{t, ts}
	c.do("POST", "/api/v1/prompts", `{"name":"team/sum #1","content":"x"}`)
	_, out := c.do("GET", "/api/v1/search?q=SUM", "")
	items := out["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["url"] != "#/prompts/team%2Fsum%20%231" {
		t.Errorf("search: %v", out)
	}
}

func TestRunCreationIsAtomicAndCounted(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, config.Config{})
	c := client{t, ts}
	exp, run := c.newRun("atom", `,"tags":[{"key":"mlflow.runName","value":"named"}]`)
	st, _ := c.do("POST", "/api/2.0/mlflow/runs/create", `{"experiment_id":"`+exp+`","tags":[{"key":"","value":"x"}]}`)
	if st != 400 {
		t.Errorf("invalid tag key: status %d, want 400", st)
	}
	st, out := c.do("POST", "/api/2.0/mlflow/runs/search", `{"experiment_ids":["`+exp+`"],"run_view_type":"ALL"}`)
	runs, _ := out["runs"].([]any)
	if st != 200 || len(runs) != 1 || runs[0].(map[string]any)["info"].(map[string]any)["run_name"] != "named" {
		t.Errorf("runs after a rejected create: %d %v", st, out)
	}
	c.do("POST", "/api/2.0/mlflow/runs/log-batch", `{"run_id":"`+run+`","metrics":[{"key":"a","value":1,"timestamp":1},{"key":"b","value":1,"timestamp":1}]}`)
	_, metrics, _ := c.raw("GET", "/metrics", "")
	for _, want := range []string{"litemlflow_runs_created_total 1", "litemlflow_metrics_logged_total 2"} {
		if !strings.Contains(string(metrics), want) {
			t.Errorf("/metrics lacks %q", want)
		}
	}
	if st, _ := c.do("POST", "/api/2.0/mlflow/runs/search", `{not json`); st != 400 {
		t.Errorf("malformed search body: status %d, want 400", st)
	}
}

func TestRunDataRejectsFutureAsOf(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, config.Config{})
	c := client{t, ts}
	_, run := c.newRun("asof", "")
	if st, _ := c.do("GET", "/api/v1/runs/"+run+"/data?as_of=99999999999999", ""); st != 400 {
		t.Errorf("future as_of: status %d, want 400", st)
	}
}

func TestLatestVersionsHonoursStagesQuery(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, config.Config{})
	c := client{t, ts}
	c.do("POST", "/api/2.0/mlflow/registered-models/create", `{"name":"m"}`)
	for i := 1; i <= 2; i++ {
		c.do("POST", "/api/2.0/mlflow/model-versions/create", `{"name":"m","source":"x"}`)
	}
	c.do("POST", "/api/2.0/mlflow/model-versions/transition-stage", `{"name":"m","version":"1","stage":"Staging"}`)
	_, out := c.do("GET", "/api/2.0/mlflow/registered-models/get-latest-versions?name=m&stages=Staging", "")
	if v := out["model_versions"].([]any); len(v) != 1 {
		t.Errorf("stages=Staging: %v", out)
	}
	st, out := c.do("POST", "/api/2.0/mlflow/model-versions/transition-stage", `{"name":"m","version":"2","stage":"Staging","archive_existing_versions":true}`)
	if st != 200 {
		t.Fatalf("transition: %d %v", st, out)
	}
	_, out = c.do("GET", "/api/2.0/mlflow/model-versions/get?name=m&version=1", "")
	if s := out["model_version"].(map[string]any)["current_stage"]; s != "Archived" {
		t.Errorf("v1 stage = %v, want Archived", s)
	}
}

func TestUIAssetsRevalidate(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, config.Config{})
	c := client{t, ts}
	_, _, h := c.raw("GET", "/ui/app.js", "")
	tag := h.Get("ETag")
	if tag == "" || h.Get("Cache-Control") != "no-cache" {
		t.Fatalf("headers: %v", h)
	}
	if st, _, _ := c.raw("GET", "/ui/app.js", "", "If-None-Match", tag); st != http.StatusNotModified {
		t.Errorf("revalidation: status %d, want 304", st)
	}
}

// Not parallel: it points TMPDIR at a private directory.
func TestDatasetUploadLeavesNoTempFiles(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	ts, _ := newTestServer(t, config.Config{MaxRequestSize: 200 << 20})
	c := client{t, ts}
	body := "--B\r\nContent-Disposition: form-data; name=\"file\"; filename=\"f\"\r\n\r\n" + strings.Repeat("x", 40<<20) + "\r\n--B--\r\n"
	if st, b, _ := c.raw("POST", "/api/v1/datasets/big/versions", body, "Content-Type", "multipart/form-data; boundary=B"); st != 200 {
		t.Fatalf("upload: %d %s", st, b)
	}
	left, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		if strings.HasPrefix(e.Name(), "multipart-") {
			t.Errorf("leaked %s", e.Name())
		}
	}
}
