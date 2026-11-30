package domain

import "context"

// A declared history load (ADR-0192 D2; ENG-3262, owner decision 2026-11-30,
// Telegram 491: option b). A delivery that arrives through an ingress's
// history lane (ADR-0119: a poller fill, a file export, bulk history) or
// inside an operator-declared initial-load window is history the business
// already had: its evidence row says so (evidence.history_load, migration
// 0095), and the known view's `history` option reads its rows that have no
// recording time from their own event time. The marker is Cambrian's own
// metadata about how a delivery arrived; it is never read from, or added to,
// a source's fields.

type historyLoadKey struct{}

// WithHistoryLoad returns ctx marking the evidence the capture writes under
// it as a declared history load.
func WithHistoryLoad(ctx context.Context) context.Context {
	return context.WithValue(ctx, historyLoadKey{}, true)
}

// HistoryLoadFrom reports whether ctx marks a declared history load.
func HistoryLoadFrom(ctx context.Context) bool {
	v, _ := ctx.Value(historyLoadKey{}).(bool)
	return v
}
