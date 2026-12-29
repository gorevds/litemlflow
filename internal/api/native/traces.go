package native

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/gorevds/litemlflow/internal/model"
	"github.com/gorevds/litemlflow/internal/otlp"
	"github.com/gorevds/litemlflow/internal/store"
)

// maxOTLPBytes caps a decompressed OTLP request when no request limit is
// configured (the body-limit middleware only sees the compressed size).
const maxOTLPBytes = 100 << 20

// IngestOTLP handles POST /v1/traces, the OTLP/HTTP endpoint, in both the
// protobuf (exporter default) and JSON encodings, optionally gzip-compressed.
func (h *Handler) IngestOTLP(w http.ResponseWriter, r *http.Request) {
	limit := h.Cfg.MaxRequestSize
	if limit <= 0 {
		limit = maxOTLPBytes
	}
	body, err := readOTLPBody(r, limit)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) || errors.Is(err, errOTLPTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, codePayloadTooLarge, err.Error())
			return
		}
		writeBadRequest(w, err)
		return
	}

	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	isProto := mediaType == "application/x-protobuf"
	var spans []model.Span
	if isProto {
		var req coltracepb.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			writeBadRequest(w, fmt.Errorf("malformed OTLP protobuf: %w", err))
			return
		}
		spans = otlp.FromProto(&req)
	} else {
		if spans, err = otlp.FromJSON(body); err != nil {
			writeBadRequest(w, err)
			return
		}
	}
	ws := workspaceFromReq(r)
	for i := range spans {
		spans[i].WorkspaceID = ws
	}
	if !h.ensureSpanRunsInWorkspace(w, r, spans) {
		return
	}
	if err := h.Store.InsertSpans(r.Context(), spans); err != nil {
		writeStoreErr(w, err)
		return
	}
	if isProto {
		// The response must use the request's encoding; an empty message
		// means every span was accepted.
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
		return
	}
	writeJSON(w, map[string]any{"partialSuccess": map[string]int{"rejectedSpans": 0}})
}

var errOTLPTooLarge = errors.New("decompressed OTLP request is too large")

func readOTLPBody(r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	switch enc := r.Header.Get("Content-Encoding"); enc {
	case "", "identity":
		return io.ReadAll(r.Body)
	case "gzip":
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, fmt.Errorf("invalid gzip body: %w", err)
		}
		defer zr.Close()
		body, err := io.ReadAll(io.LimitReader(zr, limit+1))
		if err != nil {
			return nil, fmt.Errorf("invalid gzip body: %w", err)
		}
		if int64(len(body)) > limit {
			return nil, errOTLPTooLarge
		}
		return body, nil
	default:
		return nil, fmt.Errorf("unsupported Content-Encoding %q", enc)
	}
}

// ListTraces handles GET /api/v1/traces?q=&errors=1&max_results=&page_token=.
func (h *Handler) ListTraces(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	opt := store.TraceListOptions{
		WorkspaceID: workspaceFromReq(r),
		Query:       q.Get("q"),
		ErrorsOnly:  q.Get("errors") == "1",
		PageToken:   q.Get("page_token"),
	}
	if v := q.Get("max_results"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, codeInvalidParameter, "max_results must be a positive integer")
			return
		}
		opt.MaxResults = n
	}
	res, err := h.Store.ListTraces(r.Context(), opt)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if res.Items == nil {
		res.Items = []*store.TraceSummary{}
	}
	writeJSON(w, map[string]any{"traces": res.Items, "next_page_token": res.NextPageToken})
}

// GetTrace handles GET /api/v1/traces/{traceID}.
func (h *Handler) GetTrace(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "traceID")
	spans, err := h.Store.GetSpansByTrace(r.Context(), workspaceFromReq(r), id)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if len(spans) == 0 {
		writeStoreErr(w, fmt.Errorf("trace %s: %w", id, store.ErrNotFound))
		return
	}
	writeJSON(w, map[string]any{"trace_id": id, "spans": spansSlice(spans)})
}
