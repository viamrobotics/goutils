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
	spanID := oteltrace.SpanID{1}
	// Unsampled, as the IDs must reach logs even when the trace itself is never exported.
	ctx := oteltrace.ContextWithSpanContext(context.Background(), oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID: traceID,
		SpanID:  spanID,
	}))

	fields := serverCallFields(ctx, method)
	test.That(t, fields[:4], test.ShouldResemble, []any{"trace_id", traceID.String(), "span_id", spanID.String()})
	test.That(t, fields, test.ShouldContain, "Echo")
}
