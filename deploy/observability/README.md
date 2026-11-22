# Local metrics viewer

A Docker image that receives the kernel's OpenTelemetry metrics (OTLP) and shows them on Grafana
dashboards. It is for a developer machine: look at which object reads, as-of views and history
statements are slow. It is not a production monitoring stack.

## What is in it

- `Dockerfile`: `grafana/otel-lgtm:0.40.0`, pinned by tag and digest, plus the Cambrian dashboards.
- `dashboards/`: two dashboards, provisioned in a **Cambrian** folder.
  - **Cambrian - object reads** (the home page): reads per second, p50/p95/p99 by shape and view,
    outcomes, the slowest shape/view/kind/namespace groups, as-of reads by view, history statement
    p95/p99 by family and view, statement rows, candidate rows per read.
  - **Cambrian - agent runtime**: CONWIP wait, budget overruns, fallback models, session evictions,
    schema mismatches.
- `compose.yaml`: runs it on localhost only, with fixed ports, a 1.5 GB memory cap and a named volume.

| Host port | What |
|---|---|
| `127.0.0.1:4318` | OTLP/HTTP receiver. The kernel sends here. |
| `127.0.0.1:4317` | OTLP/gRPC receiver. |
| `127.0.0.1:3300` | Grafana. Port 3300, not 3000, because Langfuse uses 3000. |
| `127.0.0.1:9090` | Prometheus, for queries from scripts. |

Grafana opens without a login (anonymous admin, the base image's default). It is bound to localhost
for that reason. Usage reporting, update checks and plugin downloads at start are switched off, so the
viewer makes no calls out.

## Build and run

From `cambrian-core/`:

```sh
docker compose -f deploy/observability/compose.yaml up -d --build
```

The stack takes 1 to 2 minutes to start. Then open <http://localhost:3300>. It idles at about 660 MB.

## Point the kernel at it

The kernel setting is `telemetry.otlp_endpoint` (schema version 5; see `docs/telemetry.md`). It is
off by default.

- Kernel on the host: `CAMBRIAN_TELEMETRY__OTLP_ENDPOINT=http://localhost:4318`
- Kernel in a container: `CAMBRIAN_TELEMETRY__OTLP_ENDPOINT=http://host.docker.internal:4318`

Or put `"telemetry": {"otlp_endpoint": "http://localhost:4318"}` in a config file stamped
`"schema_version": 5`. Restart the kernel. The boot log says `telemetry enabled` with the endpoint.
Metrics arrive every `telemetry.metrics_export_interval_seconds` (default 10 s).

Check from a script that read metrics arrived:

```sh
curl -s 'http://localhost:9090/api/v1/query' \
  --data-urlencode 'query=sum by (shape, view) (cambrian_object_read_duration_seconds_count)'
```

## Stop and remove

```sh
docker compose -f deploy/observability/compose.yaml down        # stop; keep the data
docker compose -f deploy/observability/compose.yaml down -v     # stop and delete the data volume
docker image rm cambrian-observability:local                    # remove the image
```

## Metric names

OTLP metrics land in Prometheus under these names (histograms get `_bucket`, `_count`, `_sum`):

| Kernel metric | Labels |
|---|---|
| `cambrian_object_read_duration_seconds` | shape, view, kind, namespace, outcome |
| `cambrian_object_read_candidates_total` | shape, view, kind, namespace, outcome |
| `cambrian_object_read_statement_duration_seconds` | family, shape, view |
| `cambrian_object_read_statement_rows_total` | family, shape, view |
| `cambrian_conwip_wait_ms` | none |
| `cambrian_budget_overrun_total`, `cambrian_session_eviction_total` | agent_id |
| `cambrian_fallback_model_total` | actual_model_id |
| `cambrian_schema_mismatch_total` | agent_id, mismatch_type |

Prometheus also adds `job` and `service_name` from the kernel's OTel resource.

## Changing a dashboard

Edit the JSON in `dashboards/` and rebuild. The dashboards are read-only in the Grafana UI on
purpose, so a change cannot live only in the volume. To work on one, save a copy in Grafana, then
export its JSON over the file here.

## Updating the base image

Change the tag and the digest in `Dockerfile` together. Get the digest with
`docker pull grafana/otel-lgtm:<tag>` and `docker image inspect --format '{{json .RepoDigests}}'`.
Check the bundled versions and licences again (below).

## Licences

Checked 2026-11-22 for `grafana/otel-lgtm:0.40.0`. All are open-source licences. The image runs the
components unmodified, on the developer's own machine.

| Component | Version | Licence |
|---|---|---|
| docker-otel-lgtm (the image's scripts and configs) | 0.40.0 | Apache-2.0 |
| Grafana | 13.3.0 | AGPL-3.0 |
| Prometheus | 3.16.0 | Apache-2.0 |
| Loki | 3.7.9 | AGPL-3.0 |
| Tempo | 3.1.1 | AGPL-3.0 |
| Pyroscope | 2.4.3 | AGPL-3.0 |
| OpenTelemetry Collector | 0.164.0 | Apache-2.0 |
| OpenTelemetry eBPF Instrumentation (OBI, off unless `ENABLE_OBI=true`) | 1.0.0 | Apache-2.0 |
| Red Hat UBI 9 micro (the OS layer) | 9.8 | Red Hat UBI EULA (freely redistributable) |
| Cambrian dashboards and files in this folder | | as cambrian-core |

AGPL-3.0 asks for source to be offered when *modified* software is provided to others over a network.
This image does neither: it is a local developer tool and changes no AGPL code. Do not expose it
beyond localhost or ship it to customers without checking this again.

Refs: ENG-2699 (this viewer), ENG-2693 (the kernel's OTLP exporter and read metrics).
