package model

import (
	"context"
	"strings"
)

// RootExecution is the caller's idempotency key, not an engine run ID.
// It must come from trusted daemon context, never from sandbox tags or guest input.
type RootExecution struct {
	Type            string
	ClientRequestID string
}

const (
	ExecutionAgent     = "agent"
	ExecutionScheduler = "scheduler"
)

type rootExecutionKey struct{}

func WithRootExecution(ctx context.Context, kind, id string) context.Context {
	// RPC idempotency keys are opaque. Do not send an unrepresentable key in
	// HTTP/gRPC metadata or truncate it into a different execution's identity.
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 256 || strings.IndexFunc(id, func(r rune) bool { return r < 0x20 || r > 0x7e }) >= 0 {
		return context.WithValue(ctx, rootExecutionKey{}, RootExecution{})
	}
	return context.WithValue(ctx, rootExecutionKey{}, RootExecution{Type: kind, ClientRequestID: id})
}

func RootExecutionFromContext(ctx context.Context) RootExecution {
	execution, _ := ctx.Value(rootExecutionKey{}).(RootExecution)
	return execution
}

// RequestMetadata is the request-scoped metadata an execution needs from the
// request that started it: trusted ingress headers and the caller's trace
// context. Executions that outlive their request run under the daemon root
// context and restore this metadata onto it instead of retaining the transport
// context, so every such path carries the same set.
type RequestMetadata struct {
	Execution      RootExecution
	TrustedHeaders []TrustedHeader
	TraceContext   TraceContext
}

// RequestMetadataFromContext captures the request metadata stored in ctx.
func RequestMetadataFromContext(ctx context.Context) RequestMetadata {
	return RequestMetadata{
		Execution:      RootExecutionFromContext(ctx),
		TrustedHeaders: TrustedHeadersFromContext(ctx),
		TraceContext:   TraceContextFromContext(ctx),
	}
}

// NewContextWithRequestMetadata stores metadata in ctx.
func NewContextWithRequestMetadata(ctx context.Context, metadata RequestMetadata) context.Context {
	ctx = context.WithValue(ctx, rootExecutionKey{}, metadata.Execution)
	ctx = NewContextWithTrustedHeaders(ctx, metadata.TrustedHeaders)
	return NewContextWithTraceContext(ctx, metadata.TraceContext)
}
