package app

import (
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/internal/config"
)

// REGRESSION (T-20261113-eight-config-fields-are-defaulted-some): the stdout reader's
// interval was hardcoded to 10 s and telemetry.metrics_export_interval_seconds was read
// by nothing. Unset/zero keeps the old 10 s.
func TestMetricsExportInterval_ReadsTheKey(t *testing.T) {
	t.Parallel()
	cases := map[int]time.Duration{0: 10 * time.Second, -5: 10 * time.Second, 10: 10 * time.Second, 30: 30 * time.Second}
	for in, want := range cases {
		if got := metricsExportInterval(config.TelemetryConfig{MetricsExportIntervalSeconds: in}); got != want {
			t.Errorf("metrics_export_interval_seconds=%d: got %v, want %v", in, got, want)
		}
	}
	if got := metricsExportInterval(config.DefaultConfig().Telemetry); got != defaultMetricsExportInterval {
		t.Errorf("shipped default must keep the pre-change 10 s, got %v", got)
	}
}

// ENG-2693: the OTLP URL gets the OTLP/HTTP metrics path when it names none,
// and a URL's password never reaches a log line.
func TestOTLPMetricsURL_AndRedaction(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"http://collector:4318":               "http://collector:4318/v1/metrics",
		"http://collector:4318/":              "http://collector:4318/v1/metrics",
		"https://otlp.example.com/custom":     "https://otlp.example.com/custom",
		"https://otlp.example.com/v1/metrics": "https://otlp.example.com/v1/metrics",
	} {
		if got := otlpMetricsURL(in); got != want {
			t.Errorf("otlpMetricsURL(%q) = %q, want %q", in, got, want)
		}
	}
	if got := redactedEndpoint("https://user:hunter2@collector:4318"); strings.Contains(got, "hunter2") {
		t.Errorf("redacted endpoint leaks the password: %q", got)
	}
}

// Telemetry stays off (no providers installed) with neither exporter set.
func TestInitTelemetry_OffByDefault(t *testing.T) {
	cfg := config.DefaultConfig()
	if tp, mp := initTelemetry(t.Context(), cfg); tp != nil || mp != nil {
		t.Fatalf("telemetry on with the shipped defaults: %v %v", tp, mp)
	}
}
