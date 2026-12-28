package telemetry

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	noopTrace "go.opentelemetry.io/otel/trace/noop"
)

// 无 collector（noop 路径）时，root span 仍必须携带真实、互相唯一的
// trace ID：orchestrator 的阶段耗时日志（[ResumeSandbox] ... traceID=%s）
// 以 traceID 作为单次创建的关联键，并发创建时靠它区分归属。
func TestNoopClientTracerGeneratesRealTraceIDs(t *testing.T) {
	tr := NewNoopClient().TracerProvider.Tracer("test")

	seen := make(map[trace.TraceID]bool, 4)
	for i := 0; i < 4; i++ {
		_, span := tr.Start(context.Background(), "op")
		sc := span.SpanContext()
		span.End()

		if !sc.IsValid() {
			t.Fatalf("span %d: span context invalid (trace id 全 0)", i)
		}
		if seen[sc.TraceID()] {
			t.Fatalf("span %d: trace id 重复 %s", i, sc.TraceID())
		}
		seen[sc.TraceID()] = true
	}
}

// 同一次创建的各阶段是嵌套 span，子 span 必须延续父 trace ID，
// 这样一次创建的全部阶段日志共享同一个关联键。
func TestNoopClientTracerKeepsParentTraceID(t *testing.T) {
	tr := NewNoopClient().TracerProvider.Tracer("test")

	ctx, parent := tr.Start(context.Background(), "parent")
	ptid := parent.SpanContext().TraceID()

	_, child := tr.Start(ctx, "child")
	ctid := child.SpanContext().TraceID()
	child.End()
	parent.End()

	if !ptid.IsValid() {
		t.Fatal("parent trace id 全 0")
	}
	if ctid != ptid {
		t.Fatalf("child trace id %s != parent %s", ctid, ptid)
	}
}

// New() 在无 collector 时必须把 tracer provider 装配到全局 otel：
// 业务代码通过 otel.Tracer(...) 从全局取 tracer，只修 Client 字段不够。
// 同时全局传播器也必须装配：otel 默认全局传播器是空组合，不装配则
// noop 模式丢弃入站 traceparent，跨服务 trace 断链（与 collector 路径对齐）。
func TestNewWithoutCollectorSetsGlobalTracerProvider(t *testing.T) {
	// 用例只针对无 collector 的 noop 路径。配置了 collector 时 New 会构建
	// 真实 OTLP exporter（后台 goroutine + gRPC 连接），断言照样通过（假通过）
	// 且泄漏资源，直接跳过。
	if HasCollectorEndpoint() {
		t.Skip("OTEL_COLLECTOR_GRPC_ENDPOINT configured; noop-path test not applicable")
	}

	origProp := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(noopTrace.NewTracerProvider())
		otel.SetTextMapPropagator(origProp)
	})

	c, err := New(context.Background(), "node", "svc", "commit", "ver", "instance")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// noop 路径的 Shutdown 是 no-op；注册以防未来该用例路径变化时泄漏真实 exporter。
	t.Cleanup(func() {
		_ = c.Shutdown(context.Background())
	})

	_, span := otel.Tracer("test").Start(context.Background(), "op")
	if !span.SpanContext().IsValid() {
		t.Fatal("noop 模式下全局 otel tracer 仍产出无效 span context")
	}
	span.End()

	ctx := otel.GetTextMapPropagator().Extract(context.Background(), propagation.HeaderCarrier{
		"Traceparent": {"00-11111111111111111111111111111111-2222222222222222-01"},
	})
	_, span = otel.Tracer("test").Start(ctx, "op")
	sc := span.SpanContext()
	span.End()

	want, err := trace.TraceIDFromHex("11111111111111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}
	if sc.TraceID() != want {
		t.Fatalf("全局传播器未延续入站 traceparent: got %s want %s", sc.TraceID(), want)
	}
}

// noop client 自身的 TracePropagator 必须能提取 W3C traceparent：
// 空组合会让任何经 Client 字段提取的消费方丢弃入站 trace 上下文。
func TestNoopClientPropagatorExtractsTraceparent(t *testing.T) {
	c := NewNoopClient()

	ctx := c.TracePropagator.Extract(context.Background(), propagation.HeaderCarrier{
		"Traceparent": {"00-11111111111111111111111111111111-2222222222222222-01"},
	})
	_, span := c.TracerProvider.Tracer("test").Start(ctx, "op")
	sc := span.SpanContext()
	span.End()

	want, err := trace.TraceIDFromHex("11111111111111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}
	if sc.TraceID() != want {
		t.Fatalf("noop client 传播器未延续入站 traceparent: got %s want %s", sc.TraceID(), want)
	}
}
