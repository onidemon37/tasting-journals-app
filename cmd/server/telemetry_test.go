package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestRequestAndDatabaseTracing(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	defer provider.Shutdown(context.Background())
	oldTracer := tracer
	tracer = provider.Tracer("test")
	defer func() { tracer = oldTracer }()

	histogram := databaseQueryDuration.WithLabelValues("error").(prometheus.Metric)
	count := func() uint64 {
		t.Helper()
		metric := &dto.Metric{}
		if err := histogram.Write(metric); err != nil {
			t.Fatal(err)
		}
		return metric.GetHistogram().GetSampleCount()
	}
	before := count()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /test", func(w http.ResponseWriter, r *http.Request) {
		db := databaseTracer{}
		ctx := db.TraceQueryStart(r.Context(), nil, pgx.TraceQueryStartData{
			SQL: "sensitive SQL", Args: []any{"sensitive argument"},
		})
		db.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: errors.New("sensitive database error")})
		w.WriteHeader(http.StatusInternalServerError)
	})
	handler := logging(mux, func(h http.Handler) http.Handler { return h })
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("traceparent", "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01")
	handler.ServeHTTP(httptest.NewRecorder(), req)

	if got := count(); got != before+1 {
		t.Fatalf("database error count = %d, want %d", got, before+1)
	}
	spans := exporter.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("got %d spans, want 2", len(spans))
	}
	dbSpan, requestSpan := spans[0], spans[1]
	if requestSpan.Parent.SpanID().String() != "0123456789abcdef" || requestSpan.SpanContext.TraceID().String() != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("request span did not continue incoming trace: %+v", requestSpan)
	}
	if dbSpan.Parent.SpanID() != requestSpan.SpanContext.SpanID() || dbSpan.SpanKind != trace.SpanKindClient {
		t.Fatalf("database span is not a client child of the request: %+v", dbSpan)
	}
	if dbSpan.Status.Description != "database query failed" || len(dbSpan.Attributes) != 1 || string(dbSpan.Attributes[0].Key) != "db.system" {
		t.Fatalf("database span recorded unexpected data: %+v", dbSpan)
	}
}

func TestDatabaseQuerySuccessMetric(t *testing.T) {
	histogram := databaseQueryDuration.WithLabelValues("success").(prometheus.Metric)
	before := &dto.Metric{}
	if err := histogram.Write(before); err != nil {
		t.Fatal(err)
	}
	db := databaseTracer{}
	ctx := db.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{})
	db.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})
	after := &dto.Metric{}
	if err := histogram.Write(after); err != nil {
		t.Fatal(err)
	}
	if after.GetHistogram().GetSampleCount() != before.GetHistogram().GetSampleCount()+1 {
		t.Fatal("successful database query was not recorded")
	}
}

func TestDatabaseTracingWithPostgres(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set TEST_DATABASE_URL to an isolated PostgreSQL test database")
	}
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	defer provider.Shutdown(context.Background())
	oldTracer := tracer
	tracer = provider.Tracer("test")
	defer func() { tracer = oldTracer }()

	pool, err := newDatabasePool(context.Background(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx, request := tracer.Start(context.Background(), "request")
	var result string
	if err := pool.QueryRow(ctx, "SELECT $1::text", "private value").Scan(&result); err != nil {
		t.Fatal(err)
	}
	if result != "private value" {
		t.Fatalf("unexpected query result: %q", result)
	}
	if _, err := pool.Exec(ctx, "SELECT 1 / 0"); err == nil {
		t.Fatal("expected query error")
	}
	request.End()
	spans := exporter.GetSpans()
	if len(spans) != 3 {
		t.Fatalf("got %d spans, want two database spans and one request span", len(spans))
	}
	for _, span := range spans[:2] {
		if span.Name != "postgres.query" || span.Parent.SpanID() != spans[2].SpanContext.SpanID() || len(span.Attributes) != 1 || len(span.Events) != 0 {
			t.Fatalf("unexpected database span: %+v", span)
		}
	}
	if spans[0].Status.Description != "" || spans[1].Status.Description != "database query failed" {
		t.Fatalf("unexpected query statuses: %+v, %+v", spans[0].Status, spans[1].Status)
	}
}

func TestServeStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := serve(ctx, &http.Server{Addr: "127.0.0.1:0"}); err != nil {
		t.Fatal(err)
	}
}
