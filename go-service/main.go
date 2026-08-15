package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
)

const serviceName = "go-service"

var db *sql.DB

func main() {
	ctx := context.Background()

	// Resource identifying this service on every log record.
	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceName(serviceName),
			semconv.DeploymentEnvironment("demo"),
		),
	)
	if err != nil {
		panic(fmt.Sprintf("resource: %v", err))
	}

	// OTLP/gRPC log exporter. Endpoint + insecure come from
	// OTEL_EXPORTER_OTLP_ENDPOINT (http:// scheme implies insecure).
	exporter, err := otlploggrpc.New(ctx)
	if err != nil {
		panic(fmt.Sprintf("otlp log exporter: %v", err))
	}

	// Async batch processor tuned for low latency impact so logging
	// never blocks the request path.
	batchProcessor := sdklog.NewBatchProcessor(exporter,
		sdklog.WithMaxQueueSize(2048),
		sdklog.WithExportMaxBatchSize(512),
		sdklog.WithExportInterval(time.Second),
	)
	loggerProvider := sdklog.NewLoggerProvider(
		sdklog.WithResource(res),
		sdklog.WithProcessor(batchProcessor),
	)

	// Tracer provider with no exporter: spans are recorded (AlwaysSample)
	// so trace_id/span_id are valid, but nothing is exported anywhere.
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tracerProvider)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	// Fan out every slog record to stdout (JSON) and to the OTLP bridge.
	stdoutHandler := traceContextHandler{slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug})}
	otelHandler := otelslog.NewHandler(serviceName, otelslog.WithLoggerProvider(loggerProvider))
	logger := slog.New(&fanoutHandler{handlers: []slog.Handler{stdoutHandler, otelHandler}})
	slog.SetDefault(logger)

	// Database connection (lazy; ping to fail fast on obvious misconfig).
	db, err = sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		logger.Error("open database", "error", err)
		os.Exit(1)
	}
	db.SetMaxOpenConns(5)
	if err := db.PingContext(ctx); err != nil {
		logger.Warn("initial database ping failed; will retry on request", "error", err)
	}

	addr := os.Getenv("HTTP_ADDR")
	if addr == "" {
		addr = ":8080"
	}

	mux := http.NewServeMux()
	mux.Handle("GET /healthz", otelhttp.NewHandler(http.HandlerFunc(handleHealth), "GET /healthz"))
	mux.Handle("GET /items", otelhttp.NewHandler(http.HandlerFunc(handleItems), "GET /items"))
	mux.Handle("GET /error", otelhttp.NewHandler(http.HandlerFunc(handleError), "GET /error"))

	server := &http.Server{Addr: addr, Handler: mux}

	go func() {
		logger.Info("go-service starting", "addr", addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server failed", "error", err)
			os.Exit(1)
		}
	}()

	// Graceful shutdown: drain HTTP, then flush the batch processor so no
	// buffered log records are lost on SIGTERM.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	logger.Info("go-service shutting down, flushing logs")

	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Error("http shutdown", "error", err)
	}
	// Shutdown flushes and closes the batch processor (and the exporter).
	if err := loggerProvider.Shutdown(shutdownCtx); err != nil {
		// Can't rely on the OTLP logger here; use stderr directly.
		fmt.Fprintf(os.Stderr, "logger provider shutdown: %v\n", err)
	}
	_ = tracerProvider.Shutdown(shutdownCtx)
	_ = db.Close()
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	slog.InfoContext(r.Context(), "health check")
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func handleItems(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := db.QueryContext(ctx, "SELECT id, name, price_cents FROM items ORDER BY id")
	if err != nil {
		slog.ErrorContext(ctx, "query items failed", "error", err)
		http.Error(w, `{"error":"query failed"}`, http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	type item struct {
		ID         int    `json:"id"`
		Name       string `json:"name"`
		PriceCents int    `json:"price_cents"`
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.ID, &it.Name, &it.PriceCents); err != nil {
			slog.ErrorContext(ctx, "scan item failed", "error", err)
			http.Error(w, `{"error":"scan failed"}`, http.StatusInternalServerError)
			return
		}
		items = append(items, it)
	}

	slog.InfoContext(ctx, "listed items", "count", len(items))
	writeJSON(w, items)
}

func handleError(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// Optional ?msg= lets the shutdown test tag a unique record.
	msg := r.URL.Query().Get("msg")
	if msg == "" {
		msg = "deliberate error endpoint invoked"
	}
	slog.ErrorContext(ctx, msg, "endpoint", "/error", "kind", "demo-error")
	http.Error(w, `{"error":"something went wrong"}`, http.StatusInternalServerError)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("encode response", "error", err)
	}
}

// traceContextHandler wraps a slog.Handler and injects trace_id/span_id
// attributes derived from the active span so the stdout JSON has parity
// with the OTLP records (where trace context is carried natively).
type traceContextHandler struct{ slog.Handler }

func (h traceContextHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	return h.Handler.Handle(ctx, r)
}

func (h traceContextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return traceContextHandler{h.Handler.WithAttrs(attrs)}
}

func (h traceContextHandler) WithGroup(name string) slog.Handler {
	return traceContextHandler{h.Handler.WithGroup(name)}
}

// fanoutHandler dispatches each record to every wrapped handler.
type fanoutHandler struct {
	handlers []slog.Handler
}

func (h *fanoutHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, sub := range h.handlers {
		if sub.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (h *fanoutHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, sub := range h.handlers {
		if sub.Enabled(ctx, r.Level) {
			if err := sub.Handle(ctx, r.Clone()); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (h *fanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := make([]slog.Handler, len(h.handlers))
	for i, sub := range h.handlers {
		next[i] = sub.WithAttrs(attrs)
	}
	return &fanoutHandler{handlers: next}
}

func (h *fanoutHandler) WithGroup(name string) slog.Handler {
	next := make([]slog.Handler, len(h.handlers))
	for i, sub := range h.handlers {
		next[i] = sub.WithGroup(name)
	}
	return &fanoutHandler{handlers: next}
}
