# Cambrian local metrics viewer (ENG-2699): receives the kernel's OTLP
# metrics and shows them on provisioned Grafana dashboards. For a developer
# machine only; not a production monitoring stack.
#
# Base: grafana/otel-lgtm, pinned by tag AND digest (owner decision
# 2026-11-22). It bundles an OpenTelemetry Collector (OTLP in on 4317/4318),
# Prometheus (metric store), Grafana, Loki, Tempo and Pyroscope. Licences are
# listed in README.md. Bump the tag and digest together, never the tag alone.
FROM docker.io/grafana/otel-lgtm:0.40.0@sha256:72e05804790e6e0d8c0b70a6d5ff1f721ef7b203463374631e99aa3429bd0cf6

# Cambrian dashboards, provisioned next to the base image's own providers.
COPY grafana-dashboards-cambrian.yaml /otel-lgtm/grafana/conf/provisioning/dashboards/cambrian.yaml
COPY dashboards/ /otel-lgtm/cambrian-dashboards/

# A local viewer should not phone home: no usage reporting, no update checks,
# no plugin downloads at start (the base image would otherwise fetch
# grafana-llm-app from grafana.com on every boot). The object reads dashboard
# is the home page.
ENV GF_ANALYTICS_REPORTING_ENABLED=false \
    GF_ANALYTICS_CHECK_FOR_UPDATES=false \
    GF_ANALYTICS_CHECK_FOR_PLUGIN_UPDATES=false \
    GF_PLUGINS_PREINSTALL_DISABLED=true \
    GF_DASHBOARDS_DEFAULT_HOME_DASHBOARD_PATH=/otel-lgtm/cambrian-dashboards/cambrian-object-reads.json

LABEL org.opencontainers.image.title="Cambrian metrics viewer" \
      org.opencontainers.image.description="Local OTLP receiver and Grafana dashboards for Cambrian kernel metrics" \
      org.opencontainers.image.base.name="docker.io/grafana/otel-lgtm:0.40.0"
