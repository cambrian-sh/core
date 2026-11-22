package telemetry

import (
	"context"
	"log/slog"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Bridge implements domain.TelemetryObserver and translates domain signals
// into OTel metrics and span events. Safe for concurrent use.
type Bridge struct {
	budgetOverrunCounter metric.Int64Counter
	fallbackCounter      metric.Int64Counter
	sessionLeakCounter   metric.Int64Counter
	conwipWaitHist       metric.Int64Histogram
	schemaMismatch       metric.Int64Counter
}

// NewBridge constructs a Bridge from TelemetryConfig using a default MeterProvider.
// Returns NoopTelemetryObserver when no exporter is configured.
func NewBridge(cfg config.TelemetryConfig) domain.TelemetryObserver {
	// Two exporters exist: stdout and OTLP (telemetry.otlp_endpoint, schema v5,
	// ENG-2693); prometheus_port stays retired (ENG-203).
	if !cfg.MetricsExportEnabled() {
		slog.Warn("telemetry: no exporter configured, all metrics dropped",
			"hint", "set telemetry.otlp_endpoint or telemetry.enable_stdout_exporter")
		return domain.NoopTelemetryObserver{}
	}
	mp := otel.GetMeterProvider()
	return NewBridgeWithProvider(cfg, mp)
}

// NewBridgeWithProvider constructs a Bridge with the given MeterProvider.
// For testing with in-memory readers.
func NewBridgeWithProvider(_ config.TelemetryConfig, mp metric.MeterProvider) domain.TelemetryObserver {
	meter := mp.Meter("cambrian-core")
	b := &Bridge{}
	b.budgetOverrunCounter, _ = meter.Int64Counter("cambrian_budget_overrun_total",
		metric.WithDescription("Number of step completions where token budget was exceeded"))
	b.fallbackCounter, _ = meter.Int64Counter("cambrian_fallback_model_total",
		metric.WithDescription("Number of step completions where a fallback model was used"))
	b.sessionLeakCounter, _ = meter.Int64Counter("cambrian_session_eviction_total",
		metric.WithDescription("Number of expired session tokens evicted"))
	b.conwipWaitHist, _ = meter.Int64Histogram("cambrian_conwip_wait_ms",
		metric.WithDescription("CONWIP semaphore wait time in milliseconds"))
	// cambrian_auction_no_winner_total was deleted 2026-11-14 (owner decision,
	// ENG-1335): it named the retired auction (ADR-0100) and carried an unbounded
	// task_id label. A dispatch with no eligible agent is reported on the operator
	// feed (SelectionEventPayload status "failed") and in the dispatch error.
	b.schemaMismatch, _ = meter.Int64Counter("cambrian_schema_mismatch_total",
		metric.WithDescription("Number of schema mismatches detected in handoff mapping"))
	return b
}

func (b *Bridge) OnTaskCompleted(ctx context.Context, evt domain.TaskEvent) {
	if evt.BudgetOverrun {
		b.budgetOverrunCounter.Add(ctx, 1, metric.WithAttributes(
			attribute.String("agent_id", evt.AgentID),
		))
	}
	if evt.FallbackModelUsed {
		b.fallbackCounter.Add(ctx, 1, metric.WithAttributes(
			attribute.String("actual_model_id", evt.ActualModelID),
		))
	}
}

func (b *Bridge) OnSessionEvicted(ctx context.Context, agentID string) {
	b.sessionLeakCounter.Add(ctx, 1,
		metric.WithAttributes(attribute.String("agent_id", agentID)))
}

func (b *Bridge) OnConwipWait(ctx context.Context, durationMs int64) {
	b.conwipWaitHist.Record(ctx, durationMs)
}

func (b *Bridge) OnSchemaMismatch(ctx context.Context, agentID, kind string) {
	b.schemaMismatch.Add(ctx, 1,
		metric.WithAttributes(
			attribute.String("agent_id", agentID),
			attribute.String("mismatch_type", kind),
		))
}

func (b *Bridge) OnPlanCompleted(context.Context, domain.PlanEvent)                       {}
func (b *Bridge) OnContradictionResolved(context.Context, domain.ContradictionResolution) {}
