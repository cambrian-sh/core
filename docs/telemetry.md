# Kernel metrics: sending them to a monitoring tool

The kernel records OpenTelemetry metrics. They are **off by default**: with no exporter configured,
every instrument is a no-op and nothing leaves the machine. Two exporters exist:

| Setting | What it does |
|---|---|
| `telemetry.otlp_endpoint` | Sends metrics over OTLP/HTTP to a collector. Empty = off. |
| `telemetry.enable_stdout_exporter` | Prints metrics to the kernel log (for debugging). |
| `telemetry.metrics_export_interval_seconds` | How often metrics are sent (default 10). |

## Turn on OTLP export

In `config.json` (or a tuning file), with the file stamped schema version 5:

```json
{
  "schema_version": 5,
  "telemetry": { "otlp_endpoint": "http://otel-collector:4318" }
}
```

or set `CAMBRIAN_TELEMETRY__OTLP_ENDPOINT=http://otel-collector:4318`. Restart the kernel; the boot log
says `telemetry enabled` with the endpoint.

- The value is an `http://` or `https://` URL. With no path the kernel posts to `/v1/metrics` (the
  OTLP/HTTP default); a URL with a path is used as written.
- A file stamped below schema version 5 (or not stamped) ignores `otlp_endpoint` with a warning, and
  so does the console's config store: the key did nothing before version 5, so an old value is never
  trusted to name a collector. Stamp the file `"schema_version": 5` or use the environment variable.
- A collector that needs headers (an API key) gets them from the exporter's standard variable
  `OTEL_EXPORTER_OTLP_HEADERS` (e.g. `api-key=…`), never from the config file.
- An unreachable collector does not stop the kernel; each failed export is logged.

## Where to point it

Any OTLP/HTTP receiver works:

- **On a developer machine:** the local viewer in `deploy/observability/` (a Docker image with an
  OTLP receiver and provisioned Grafana dashboards). Run it, then set
  `CAMBRIAN_TELEMETRY__OTLP_ENDPOINT=http://localhost:4318`. See its README.
- **Grafana / Prometheus:** run an OpenTelemetry Collector (or Grafana Alloy) with an `otlp` receiver
  (HTTP, port 4318) and a `prometheus` or `prometheusremotewrite` exporter.
- **Datadog:** the Datadog Agent with OTLP ingest enabled (HTTP, port 4318).
- **Any vendor with an OTLP endpoint:** use its URL and put its key in `OTEL_EXPORTER_OTLP_HEADERS`.

## What is measured

| Metric | Type | Labels |
|---|---|---|
| `cambrian_object_read_duration_seconds` | histogram | shape, view, kind, namespace, outcome |
| `cambrian_object_read_candidates_total` | counter | shape, view, kind, namespace, outcome |
| `cambrian_object_read_statement_duration_seconds` | histogram | family, shape, view |
| `cambrian_object_read_statement_rows_total` | counter | family, shape, view |
| `cambrian_conwip_wait_ms`, `cambrian_budget_overrun_total`, `cambrian_fallback_model_total`, `cambrian_session_eviction_total`, `cambrian_schema_mismatch_total` | agent runtime | see the metric descriptions |

Object read labels are bounded; they never carry an id or a value:

- `shape`: `point` (GetObject, also as of a date), `list`, `batch`, `series`.
- `view`: `current` (no as-of date), `observed`, `reconstructed`, `known`, `known:estimate`,
  `known:admit`.
- `kind` and `namespace`: the object kind the read resolved (`mixed` for a batch over several kinds),
  else `unknown`.
- `outcome`: `ok`, `not_found`, `invalid`, `error`.

The statement metrics time each history statement inside an as-of read, one point per statement
(a statement covers up to 100 objects of a list or batch). `family` is `observations`, `items`
(knowledge items), `mints`, `links`, `confirmations` (freshness) or `erased` (erased-input traces);
the rows counter counts the rows each returned after the access check.

`cambrian_object_read_candidates_total` counts the readable candidate rows (the latest row per
property, source and value type) handed to the winner choice. Rows hidden from the reader are removed
inside the database statement and are not counted here; the read benchmark measures them.

Refs: ENG-2693 (exporter and read metrics), ENG-2691 (read benchmark), ENG-203 (the earlier
retirement of `otlp_endpoint`).
