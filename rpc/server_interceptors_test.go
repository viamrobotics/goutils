package rpc

import (
	"context"
	"testing"

	oteltrace "go.opentelemetry.io/otel/trace"
	"go.viam.com/test"
)

func TestServerCallFieldsTraceID(t *testing.T) {
	const method = "/proto.rpc.examples.echo.v1.EchoService/Echo"

	test.That(t, serverCallFields(context.Background(), method), test.ShouldNotContain, "trace_id")

	traceID, err := oteltrace.TraceIDFromHex("0af7651916cd43dd8448eb211c80319c")
	test.That(t, err, test.ShouldBeNil)
	// Unsampled, as the trace ID must reach logs even when the trace itself is never exported.
	ctx := oteltrace.ContextWithSpanContext(context.Background(), oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID: traceID,
		SpanID:  oteltrace.SpanID{1},
	}))

	fields := serverCallFields(ctx, method)
	test.That(t, fields[:2], test.ShouldResemble, []any{"trace_id", traceID.String()})
	test.That(t, fields, test.ShouldContain, "Echo")
}
