package observability

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	logs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	traces "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
)

func TestOTLPGRPCExportsTracesAndLogs(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gotTrace := make(chan *traces.ExportTraceServiceRequest, 1)
	gotLog := make(chan *logs.ExportLogsServiceRequest, 1)
	collector := grpc.NewServer()
	traces.RegisterTraceServiceServer(collector, &traceCollector{requests: gotTrace})
	logs.RegisterLogsServiceServer(collector, &logCollector{requests: gotLog})
	go func() { _ = collector.Serve(listener) }()
	t.Cleanup(collector.Stop)

	exportTestSignals(t, "http://"+listener.Addr().String(), "grpc")
	select {
	case req := <-gotTrace:
		if got := req.GetResourceSpans()[0].GetScopeSpans()[0].GetSpans()[0].GetName(); got != "test-span" {
			t.Fatalf("unexpected span name: %q", got)
		}
	default:
		t.Fatal("gRPC collector received no traces")
	}
	select {
	case req := <-gotLog:
		if got := req.GetResourceLogs()[0].GetScopeLogs()[0].GetLogRecords()[0].GetBody().GetStringValue(); got != "test-log" {
			t.Fatalf("unexpected log body: %q", got)
		}
	default:
		t.Fatal("gRPC collector received no logs")
	}
}

func TestOTLPHTTPUsesSignalPathsUnderBaseURL(t *testing.T) {
	paths := make(chan string, 2)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.Path
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	t.Cleanup(collector.Close)
	exportTestSignals(t, collector.URL+"/proxy/otlp/", "")
	got := make(map[string]bool)
	for range 2 {
		select {
		case path := <-paths:
			got[path] = true
		default:
			t.Fatalf("expected both OTLP requests, got %v", got)
		}
	}
	if !got["/proxy/otlp/v1/traces"] || !got["/proxy/otlp/v1/logs"] {
		t.Fatalf("unexpected OTLP paths: %v", got)
	}
}

func exportTestSignals(t *testing.T, endpoint, protocol string) {
	t.Helper()
	tracer, logger, propagator := otel.GetTracerProvider(), otel.GetLoggerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(tracer)
		otel.SetLoggerProvider(logger)
		otel.SetTextMapPropagator(propagator)
	})
	t.Setenv("OTEL_ENABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", protocol)
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "false")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runtime, err := Start(ctx, ConfigFromEnv("otlp-test", "1"))
	if err != nil {
		t.Fatal(err)
	}
	spanCtx, span := otel.Tracer("otlp-test").Start(ctx, "test-span")
	runtime.Emit(spanCtx, "otlp-test", "test-log")
	span.End()
	if err := runtime.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

type traceCollector struct {
	traces.UnimplementedTraceServiceServer
	requests chan<- *traces.ExportTraceServiceRequest
}

func (c *traceCollector) Export(_ context.Context, req *traces.ExportTraceServiceRequest) (*traces.ExportTraceServiceResponse, error) {
	c.requests <- req
	return &traces.ExportTraceServiceResponse{}, nil
}

type logCollector struct {
	logs.UnimplementedLogsServiceServer
	requests chan<- *logs.ExportLogsServiceRequest
}

func (c *logCollector) Export(_ context.Context, req *logs.ExportLogsServiceRequest) (*logs.ExportLogsServiceResponse, error) {
	c.requests <- req
	return &logs.ExportLogsServiceResponse{}, nil
}
