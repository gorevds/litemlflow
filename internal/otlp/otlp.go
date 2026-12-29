// Package otlp maps OpenTelemetry trace exports to model.Span. It is shared by
// the gRPC receiver and the HTTP endpoint (protobuf and JSON encodings) so all
// three store the same span identically.
//
// Mapping policy is best-effort: an ID of unexpected length or format is kept
// verbatim rather than rejected.
package otlp

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"

	"github.com/gorevds/litemlflow/internal/model"
)

// RunIDAttr links spans to a run. It is read from the span's own attributes
// first, then from the resource.
const RunIDAttr = "litemlflow.run_id"

// span is the encoding-independent form both decoders produce.
type span struct {
	traceID, spanID, parentID string
	name                      string
	kind, status              int
	statusMessage             string
	start, end                int64
	attrs                     map[string]any
	events                    []map[string]any
}

func (s span) toModel(resource map[string]any) model.Span {
	runID, _ := s.attrs[RunIDAttr].(string)
	if runID == "" {
		runID, _ = resource[RunIDAttr].(string)
	}
	out := model.Span{
		ID: s.spanID, TraceID: s.traceID, ParentID: s.parentID, RunID: runID,
		Name: s.name, Kind: kindString(s.kind),
		StartTimeNS: s.start,
		StatusCode:  statusString(s.status), StatusMessage: s.statusMessage,
	}
	if s.end > 0 {
		end := s.end
		out.EndTimeNS = &end
	}
	if len(s.attrs) > 0 {
		out.AttributesJSON = marshal(s.attrs)
	}
	if len(s.events) > 0 {
		out.EventsJSON = marshal(s.events)
	}
	return out
}

func marshal(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func kindString(k int) string {
	switch k {
	case 1:
		return "INTERNAL"
	case 2:
		return "SERVER"
	case 3:
		return "CLIENT"
	case 4:
		return "PRODUCER"
	case 5:
		return "CONSUMER"
	}
	return ""
}

func statusString(c int) string {
	switch c {
	case 1:
		return "OK"
	case 2:
		return "ERROR"
	}
	return "UNSET"
}

// finite makes a double JSON-encodable: NaN and ±Inf become strings.
func finite(f float64) any {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return f
}

func event(name string, timeNS int64, attrs map[string]any) map[string]any {
	e := map[string]any{"name": name, "time_ns": timeNS}
	if len(attrs) > 0 {
		e["attributes"] = attrs
	}
	return e
}

// clampNano converts an unsigned nanosecond timestamp to the signed column.
func clampNano(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

// ---- protobuf ---------------------------------------------------------------

// FromProto maps a decoded protobuf export request.
func FromProto(req *coltracepb.ExportTraceServiceRequest) []model.Span {
	var out []model.Span
	for _, rs := range req.GetResourceSpans() {
		resource := protoAttrs(rs.GetResource().GetAttributes())
		for _, ss := range rs.GetScopeSpans() {
			for _, sp := range ss.GetSpans() {
				if sp == nil {
					continue
				}
				s := span{
					traceID: hex.EncodeToString(sp.TraceId), spanID: hex.EncodeToString(sp.SpanId),
					parentID: hex.EncodeToString(sp.ParentSpanId),
					name:     sp.Name, kind: int(sp.Kind),
					status: int(sp.GetStatus().GetCode()), statusMessage: sp.GetStatus().GetMessage(),
					start: clampNano(sp.StartTimeUnixNano), end: clampNano(sp.EndTimeUnixNano),
					attrs: protoAttrs(sp.Attributes),
				}
				for _, e := range sp.Events {
					s.events = append(s.events, event(e.GetName(), clampNano(e.GetTimeUnixNano()), protoAttrs(e.GetAttributes())))
				}
				out = append(out, s.toModel(resource))
			}
		}
	}
	return out
}

func protoAttrs(in []*commonpb.KeyValue) map[string]any {
	out := make(map[string]any, len(in))
	for _, kv := range in {
		if kv != nil {
			out[kv.Key] = protoValue(kv.Value)
		}
	}
	return out
}

func protoValue(v *commonpb.AnyValue) any {
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		return x.StringValue
	case *commonpb.AnyValue_BoolValue:
		return x.BoolValue
	case *commonpb.AnyValue_IntValue:
		return x.IntValue
	case *commonpb.AnyValue_DoubleValue:
		return finite(x.DoubleValue)
	case *commonpb.AnyValue_BytesValue:
		return base64.StdEncoding.EncodeToString(x.BytesValue)
	case *commonpb.AnyValue_ArrayValue:
		vals := x.ArrayValue.GetValues()
		out := make([]any, len(vals))
		for i, e := range vals {
			out[i] = protoValue(e)
		}
		return out
	case *commonpb.AnyValue_KvlistValue:
		return protoAttrs(x.KvlistValue.GetValues())
	}
	return nil
}

// ---- JSON -------------------------------------------------------------------

// flexInt accepts the two spellings of 64-bit integers seen in OTLP/JSON: the
// protobuf-JSON string ("123") and a plain number.
type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		*f = flexInt(n)
		return nil
	}
	n, err := strconv.ParseFloat(s, 64) // 1.7e18 from JavaScript exporters
	if err != nil || math.IsNaN(n) || math.Abs(n) >= math.MaxInt64 {
		return fmt.Errorf("invalid integer %s", b)
	}
	*f = flexInt(int64(n))
	return nil
}

// flexEnum accepts an enum as a number or as its protobuf name.
type flexEnum int

var enumNames = map[string]flexEnum{
	"SPAN_KIND_INTERNAL": 1, "SPAN_KIND_SERVER": 2, "SPAN_KIND_CLIENT": 3,
	"SPAN_KIND_PRODUCER": 4, "SPAN_KIND_CONSUMER": 5,
	"STATUS_CODE_OK": 1, "STATUS_CODE_ERROR": 2,
}

func (f *flexEnum) UnmarshalJSON(b []byte) error {
	if n, err := strconv.Atoi(strings.Trim(string(b), `"`)); err == nil {
		*f = flexEnum(n)
		return nil
	}
	var name string
	if err := json.Unmarshal(b, &name); err != nil {
		return err
	}
	*f = enumNames[name]
	return nil
}

type jsonKV struct {
	Key   string    `json:"key"`
	Value jsonValue `json:"value"`
}

// jsonValue is an AnyValue. Pointers tell an explicit "" or 0 from absence.
type jsonValue struct {
	String *string          `json:"stringValue"`
	Bool   *bool            `json:"boolValue"`
	Int    *flexInt         `json:"intValue"`
	Double *json.RawMessage `json:"doubleValue"` // number, or "NaN"/"Infinity"
	Bytes  *string          `json:"bytesValue"`
	Array  *struct {
		Values []jsonValue `json:"values"`
	} `json:"arrayValue"`
	KVList *struct {
		Values []jsonKV `json:"values"`
	} `json:"kvlistValue"`
}

func (v jsonValue) decode() any {
	switch {
	case v.String != nil:
		return *v.String
	case v.Bool != nil:
		return *v.Bool
	case v.Int != nil:
		return int64(*v.Int)
	case v.Double != nil:
		f, err := strconv.ParseFloat(strings.Trim(string(*v.Double), `"`), 64)
		if err != nil {
			return nil
		}
		return finite(f)
	case v.Bytes != nil:
		return *v.Bytes
	case v.Array != nil:
		out := make([]any, len(v.Array.Values))
		for i, e := range v.Array.Values {
			out[i] = e.decode()
		}
		return out
	case v.KVList != nil:
		return jsonAttrs(v.KVList.Values)
	}
	return nil
}

func jsonAttrs(in []jsonKV) map[string]any {
	out := make(map[string]any, len(in))
	for _, kv := range in {
		out[kv.Key] = kv.Value.decode()
	}
	return out
}

type jsonRequest struct {
	ResourceSpans []struct {
		Resource struct {
			Attributes []jsonKV `json:"attributes"`
		} `json:"resource"`
		ScopeSpans []struct {
			Spans []struct {
				TraceID           string   `json:"traceId"`
				SpanID            string   `json:"spanId"`
				ParentSpanID      string   `json:"parentSpanId"`
				Name              string   `json:"name"`
				Kind              flexEnum `json:"kind"`
				StartTimeUnixNano flexInt  `json:"startTimeUnixNano"`
				EndTimeUnixNano   flexInt  `json:"endTimeUnixNano"`
				Attributes        []jsonKV `json:"attributes"`
				Events            []struct {
					Name         string   `json:"name"`
					TimeUnixNano flexInt  `json:"timeUnixNano"`
					Attributes   []jsonKV `json:"attributes"`
				} `json:"events"`
				Status struct {
					Code    flexEnum `json:"code"`
					Message string   `json:"message"`
				} `json:"status"`
			} `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

// FromJSON maps an OTLP/JSON export request.
func FromJSON(body []byte) ([]model.Span, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	var req jsonRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	var out []model.Span
	for _, rs := range req.ResourceSpans {
		resource := jsonAttrs(rs.Resource.Attributes)
		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				s := span{
					traceID: jsonID(sp.TraceID), spanID: jsonID(sp.SpanID), parentID: jsonID(sp.ParentSpanID),
					name: sp.Name, kind: int(sp.Kind),
					status: int(sp.Status.Code), statusMessage: sp.Status.Message,
					start: int64(sp.StartTimeUnixNano), end: int64(sp.EndTimeUnixNano),
					attrs: jsonAttrs(sp.Attributes),
				}
				for _, e := range sp.Events {
					s.events = append(s.events, event(e.Name, int64(e.TimeUnixNano), jsonAttrs(e.Attributes)))
				}
				out = append(out, s.toModel(resource))
			}
		}
	}
	return out, nil
}

// jsonID lower-cases hex IDs (OTLP/JSON allows either case) so a trace sent
// partly over gRPC and partly over HTTP stays one trace.
func jsonID(id string) string {
	if _, err := hex.DecodeString(id); err == nil {
		return strings.ToLower(id)
	}
	return id
}
