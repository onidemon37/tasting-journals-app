package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
)

var databaseQueryDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "app_database_query_duration_seconds",
	Help:    "Duration of PostgreSQL queries, labeled by outcome.",
	Buckets: prometheus.DefBuckets,
}, []string{"outcome"})

type databaseQueryKey struct{}

type databaseQuery struct {
	start time.Time
	span  trace.Span
}

type databaseTracer struct{}

func newDatabasePool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database configuration: %w", err)
	}
	config.ConnConfig.Tracer = databaseTracer{}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("create database pool: %w", err)
	}
	return pool, nil
}

func (databaseTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	start := time.Now()
	ctx, span := tracer.Start(ctx, "postgres.query", trace.WithSpanKind(trace.SpanKindClient))
	span.SetAttributes(attribute.String("db.system", "postgresql"))
	return context.WithValue(ctx, databaseQueryKey{}, databaseQuery{start: start, span: span})
}

func (databaseTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	query := ctx.Value(databaseQueryKey{}).(databaseQuery)
	outcome := "success"
	if data.Err != nil {
		outcome = "error"
		query.span.SetStatus(codes.Error, "database query failed")
	}
	databaseQueryDuration.WithLabelValues(outcome).Observe(time.Since(query.start).Seconds())
	query.span.End()
}

// setupTracing wires up OpenTelemetry tracing when OTEL_EXPORTER_OTLP_ENDPOINT
// is set. If it's unset, tracing stays disabled: otel's default no-op tracer
// is used and this makes no network calls. The returned shutdown func should
// be called (best-effort) before the process exits so buffered spans flush.
func setupTracing(ctx context.Context) (shutdown func(context.Context) error, err error) {
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if endpoint == "" {
		return func(context.Context) error { return nil }, nil
	}

	serviceName := envDefault("OTEL_SERVICE_NAME", "tasting-journals-app")

	opts := []otlptracegrpc.Option{otlptracegrpc.WithEndpoint(endpoint)}
	if os.Getenv("OTEL_EXPORTER_OTLP_INSECURE") != "false" {
		opts = append(opts, otlptracegrpc.WithInsecure())
	}

	exporter, err := otlptrace.New(ctx, otlptracegrpc.NewClient(opts...))
	if err != nil {
		return nil, err
	}

	res, err := resource.New(ctx,
		resource.WithAttributes(semconv.ServiceName(serviceName)),
	)
	if err != nil {
		return nil, err
	}

	provider := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	slog.Default().Info("tracing enabled", "endpoint", endpoint, "service_name", serviceName)
	return provider.Shutdown, nil
}

func envDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
