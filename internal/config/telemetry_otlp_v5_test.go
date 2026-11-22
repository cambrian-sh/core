package config

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Schema v5 (owner decision 2026-11-22, ENG-2693) brings telemetry.otlp_endpoint
// back with the OTLP exporter. A v5 file and CAMBRIAN_TELEMETRY__OTLP_ENDPOINT
// are read; a layer older than v5 (and the config store) still drops it with a
// WARN naming the ticket, because its value was inert when written.
func TestOTLPEndpoint_ReadFromAV5FileAndTheEnvironmentOnly(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	retiredLogged.Range(func(k, _ any) bool { retiredLogged.Delete(k); return true })

	load := func(t *testing.T, tuning string, store Store) *Config {
		t.Helper()
		dir := baseBundle(t)
		if tuning != "" {
			writeCfg(t, dir, "tuning.json", tuning)
		}
		cfg, _, _, err := loadMergedReport(filepath.Join(dir, "config.json"), store)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("validate: %v", err)
		}
		return cfg
	}

	cfg := load(t, `{"schema_version": 5, "telemetry": {"otlp_endpoint": "http://collector:4318"}}`, nil)
	if cfg.Telemetry.OTLPEndpoint != "http://collector:4318" || !cfg.Telemetry.MetricsExportEnabled() {
		t.Errorf("v5 file: otlp_endpoint = %q, enabled %v", cfg.Telemetry.OTLPEndpoint, cfg.Telemetry.MetricsExportEnabled())
	}

	for name, tuning := range map[string]string{
		"v4 file":        `{"schema_version": 4, "telemetry": {"otlp_endpoint": "http://stale:4318", "enable_stdout_exporter": true}}`,
		"unstamped file": `{"telemetry": {"otlp_endpoint": "http://stale:4318", "enable_stdout_exporter": true}}`,
		"v1 flat file":   `{"execution": {"ewma_alpha": 0.42}, "telemetry": {"otlp_endpoint": "http://stale:4318", "enable_stdout_exporter": true}}`,
	} {
		cfg := load(t, tuning, nil)
		if cfg.Telemetry.OTLPEndpoint != "" {
			t.Errorf("%s: a pre-v5 otlp_endpoint was honoured: %q", name, cfg.Telemetry.OTLPEndpoint)
		}
		if !cfg.Telemetry.EnableStdoutExporter {
			t.Errorf("%s: the same layer's other telemetry keys were lost", name)
		}
	}
	if logs := buf.String(); !strings.Contains(logs, "older than schema v5") || !strings.Contains(logs, "ENG-2693") {
		t.Errorf("no v5 WARN for a pre-v5 otlp_endpoint:\n%s", logs)
	}

	if cfg := load(t, "", mapStore{"telemetry.otlp_endpoint": "http://stored:4318"}); cfg.Telemetry.OTLPEndpoint != "" {
		t.Errorf("config store otlp_endpoint honoured: %q", cfg.Telemetry.OTLPEndpoint)
	}

	t.Setenv("CAMBRIAN_TELEMETRY__OTLP_ENDPOINT", "https://env-collector:4318/v1/metrics")
	if cfg := load(t, "", nil); cfg.Telemetry.OTLPEndpoint != "https://env-collector:4318/v1/metrics" {
		t.Errorf("environment otlp_endpoint = %q", cfg.Telemetry.OTLPEndpoint)
	}
	if CurrentSchemaVersion != SchemaV5OTLPRestored {
		t.Errorf("CurrentSchemaVersion = %d, want %d", CurrentSchemaVersion, SchemaV5OTLPRestored)
	}
}

// otlp_endpoint must be an http(s) URL with a host; the error never echoes the
// value (a URL may carry a password).
func TestOTLPEndpoint_ValidatedAsAURL(t *testing.T) {
	for _, bad := range []string{"collector:4317", "ftp://c:1", "http://", "://x"} {
		errs := TelemetryConfig{OTLPEndpoint: bad}.validationErrors()
		if len(errs) != 1 {
			t.Errorf("%q: errors %v, want one", bad, errs)
		}
	}
	errs := TelemetryConfig{OTLPEndpoint: "ftp://user:hunter2@c:1"}.validationErrors()
	if len(errs) != 1 || strings.Contains(errs[0], "hunter2") {
		t.Errorf("error echoes the value: %v", errs)
	}
	for _, good := range []string{"", "http://otel-collector:4318", "https://otlp.example.com/v1/metrics"} {
		if errs := (TelemetryConfig{OTLPEndpoint: good}).validationErrors(); len(errs) != 0 {
			t.Errorf("%q refused: %v", good, errs)
		}
	}
}

// The explicit config-migrate drops a pre-v5 otlp_endpoint and stamps v5; a v5
// file's value is kept and the file is left alone.
func TestMigrateFileInPlace_OTLPEndpointByLayerVersion(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.json")
	writeCfg(t, dir, "old.json", `{"schema_version": 4, "telemetry": {"otlp_endpoint": "http://stale:4318", "trace_sampling_rate": 0.5}}`)
	got, err := MigrateFileInPlace(old)
	if err != nil || len(got) != 1 || got[0] != "telemetry.otlp_endpoint" {
		t.Fatalf("migrate v4 = %v, %v", got, err)
	}
	b, _ := os.ReadFile(old)
	if strings.Contains(string(b), "otlp_endpoint") || !strings.Contains(string(b), `"schema_version": 5`) ||
		!strings.Contains(string(b), `"trace_sampling_rate": 0.5`) {
		t.Errorf("migrated v4 file:\n%s", b)
	}

	cur := filepath.Join(dir, "cur.json")
	body := `{"schema_version": 5, "telemetry": {"otlp_endpoint": "http://collector:4318"}}`
	writeCfg(t, dir, "cur.json", body)
	if got, err := MigrateFileInPlace(cur); err != nil || len(got) != 0 {
		t.Fatalf("migrate v5 = %v, %v; want nothing", got, err)
	}
	if b, _ := os.ReadFile(cur); string(b) != body {
		t.Errorf("v5 file rewritten:\n%s", b)
	}
}
