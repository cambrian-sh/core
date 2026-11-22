package app

import (
	"context"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdoutmetric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/cambrian-sh/core/internal/config"
)

// defaultMetricsExportInterval is the period used when
// telemetry.metrics_export_interval_seconds is unset or not positive. It equals the
// shipped default (DefaultConfig: 10) and the interval that was hardcoded before the
// key was threaded here, so an unset key behaves exactly as before.
const defaultMetricsExportInterval = 10 * time.Second

// metricsExportInterval is the PeriodicReader interval for telemetry
// (telemetry.metrics_export_interval_seconds). The key was parsed, defaulted and
// shipped in config.example.json but read by nothing (AGENTS.md §3.4;
// T-20261113-eight-config-fields-are-defaulted-some).
func metricsExportInterval(t config.TelemetryConfig) time.Duration {
	if t.MetricsExportIntervalSeconds <= 0 {
		return defaultMetricsExportInterval
	}
	return time.Duration(t.MetricsExportIntervalSeconds) * time.Second
}

// initTelemetry installs the OTel providers the config asks for. Two metric
// exporters exist: stdout (telemetry.enable_stdout_exporter) and OTLP over HTTP
// to a collector (telemetry.otlp_endpoint, schema v5; owner decision 2026-11-22,
// ENG-2693). Either switches telemetry on; with neither, nothing is installed and
// every instrument stays the global no-op (prometheus_port stays retired, ENG-203).
//
// OTLP/HTTP rather than OTLP/gRPC: one exporter module was approved, and HTTP
// works through ordinary proxies and load balancers; every common collector
// (OpenTelemetry Collector, Grafana Alloy, the Datadog agent) accepts it.
func initTelemetry(ctx context.Context, cfg *config.Config) (*sdktrace.TracerProvider, *sdkmetric.MeterProvider) {
	if !cfg.Telemetry.MetricsExportEnabled() {
		return nil, nil // ADR-0057 (D11): telemetry off by default — stay silent.
	}
	endpoint := strings.TrimSpace(cfg.Telemetry.OTLPEndpoint)
	// ADR-0057 (D11): announce telemetry activation for transparency (only when enabled).
	slog.Info("telemetry enabled", "stdout_exporter", cfg.Telemetry.EnableStdoutExporter, "otlp_endpoint", redactedEndpoint(endpoint))
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.TraceIDRatioBased(cfg.Telemetry.TraceSamplingRate)),
	)
	otel.SetTracerProvider(tp)

	interval := metricsExportInterval(cfg.Telemetry)
	var mpOpts []sdkmetric.Option
	if cfg.Telemetry.EnableStdoutExporter {
		stdoutExp, err := stdoutmetric.New(stdoutmetric.WithPrettyPrint())
		if err != nil {
			slog.Warn("telemetry: failed to create stdout metric exporter", "err", err)
		} else {
			mpOpts = append(mpOpts, sdkmetric.WithReader(
				sdkmetric.NewPeriodicReader(stdoutExp, sdkmetric.WithInterval(interval)),
			))
		}
	}
	if endpoint != "" {
		// New does not dial: an unreachable collector costs a logged export error
		// from the SDK's error handler, never a failed boot.
		otlpExp, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithEndpointURL(otlpMetricsURL(endpoint)))
		if err != nil {
			// Validate has already refused a malformed URL; this is the exporter's
			// own refusal, reported rather than swallowed (AGENTS.md §3.2).
			slog.Warn("telemetry: failed to create OTLP metric exporter", "endpoint", redactedEndpoint(endpoint), "err", err)
		} else {
			mpOpts = append(mpOpts, sdkmetric.WithReader(
				sdkmetric.NewPeriodicReader(otlpExp, sdkmetric.WithInterval(interval)),
			))
		}
	}
	mp := sdkmetric.NewMeterProvider(mpOpts...)
	otel.SetMeterProvider(mp)
	return tp, mp
}

// redactedEndpoint is the endpoint for a log line: a password in the URL's
// userinfo is masked (never log a credential).
func redactedEndpoint(endpoint string) string {
	if endpoint == "" {
		return ""
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "(unparseable)"
	}
	return u.Redacted()
}

// otlpMetricsURL is the URL the exporter posts to: the endpoint as written, or
// <endpoint>/v1/metrics (the OTLP/HTTP metrics path) when it names no path. The
// exporter takes a URL's path verbatim, so "http://collector:4318" alone would
// post to the collector's root. Headers a collector needs (an API key) come from
// the exporter's standard OTEL_EXPORTER_OTLP_HEADERS variable, never the config.
func otlpMetricsURL(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return endpoint // Validate refuses it first; the exporter reports it too
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/metrics"
	}
	return u.String()
}
