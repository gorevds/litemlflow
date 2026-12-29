// Package grpcotlp implements a gRPC OTLP/TraceService receiver.
//
// Requests are mapped to model.Span by internal/otlp, which the HTTP OTLP
// endpoint (internal/api/native IngestOTLP) uses as well.
//
// Wire protocol: opentelemetry.proto.collector.trace.v1.TraceService.Export
// Dependency rationale: docs/adr/0002-grpc-otlp-deps.md
package grpcotlp

import (
	"context"
	"errors"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/gorevds/litemlflow/internal/otlp"
	"github.com/gorevds/litemlflow/internal/store"
)

// traceServiceServer implements TraceServiceServer.
type traceServiceServer struct {
	coltracepb.UnimplementedTraceServiceServer
	store store.Store
	authz Authorizer
}

// workspaceFromContext resolves the target workspace from `x-workspace`
// metadata, defaulting to "default" — the gRPC analogue of the HTTP
// X-Workspace header handled by the server's workspace middleware.
func workspaceFromContext(ctx context.Context) string {
	md, _ := metadata.FromIncomingContext(ctx)
	if v := md.Get("x-workspace"); len(v) > 0 && v[0] != "" {
		return v[0]
	}
	return "default"
}

// Export implements TraceServiceServer.Export.
//
// The span mapping lives in internal/otlp.
func (t *traceServiceServer) Export(
	ctx context.Context,
	req *coltracepb.ExportTraceServiceRequest,
) (*coltracepb.ExportTraceServiceResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "nil request")
	}

	// Workspace scoping mirrors the HTTP OTLP endpoint: resolve the
	// workspace (unknown ones are rejected, as workspaceMiddleware does) and
	// apply the write check before doing any work. Run linkage is validated
	// below, once the spans are decoded.
	ws := workspaceFromContext(ctx)
	if ws != "default" {
		if _, err := t.store.GetWorkspace(ctx, ws); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, status.Errorf(codes.InvalidArgument, "unknown workspace: %s", ws)
			}
			return nil, status.Error(codes.Internal, "workspace lookup failed")
		}
	}
	if t.authz != nil {
		if err := t.authz(ctx, ws, userFromContext(ctx)); err != nil {
			if _, ok := status.FromError(err); ok {
				return nil, err
			}
			return nil, status.Error(codes.PermissionDenied, err.Error())
		}
	}

	spans := otlp.FromProto(req)
	for i := range spans {
		spans[i].WorkspaceID = ws
	}

	// Every linked run must live in the workspace so a caller cannot attach
	// spans to — and inject content into — another tenant's run.
	seen := map[string]bool{}
	for _, sp := range spans {
		if sp.RunID == "" || seen[sp.RunID] {
			continue
		}
		seen[sp.RunID] = true
		if _, err := t.store.GetRunInWorkspace(ctx, sp.RunID, ws); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, status.Errorf(codes.NotFound, "run %s not found", sp.RunID)
			}
			return nil, status.Error(codes.Internal, "run lookup failed")
		}
	}

	if len(spans) > 0 {
		if err := t.store.InsertSpans(ctx, spans); err != nil {
			if errors.Is(err, store.ErrConflict) {
				return nil, status.Errorf(codes.AlreadyExists, "insert spans: %v", err)
			}
			return nil, status.Errorf(codes.Internal, "insert spans: %v", err)
		}
	}

	return &coltracepb.ExportTraceServiceResponse{
		PartialSuccess: &coltracepb.ExportTracePartialSuccess{
			RejectedSpans: 0,
		},
	}, nil
}
