package network

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
)

// recordCompletionRefusal writes a model completion that the gateway refused at
// a spend limit to the run ledger: the session's token ceiling (ADR-0131 D3) or
// the principal's budget (ENGINE-REQ-36). ENGINE-REQ-1 "No grant, no resource"
// needs each refusal of compute in the ledger, as a refused tool call is
// (CAMBR-DF76) and a refused memory read is (CAMBR-DF317); CAMBR-DF318.
//
// Only spend refusals are recorded: they are the engine's own control decision.
// A provider fault or a cancelled call is not a refusal. The entry holds the
// reason only, never the prompt. The same rules as a recall entry decide whether
// one is placed: the ledger is on, and the caller holds a lease the kernel
// issued. Best-effort like every ledger write: the caller gets the same error
// whether or not the entry was written.
func (s *Server) recordCompletionRefusal(ctx context.Context, lease domain.LeaseID, err error) {
	if err == nil || !s.ledgerOn() || lease == "" {
		return
	}
	if !errors.Is(err, llm.ErrSpendCeiling) && !errors.Is(err, llm.ErrSpendBudget) {
		return
	}
	b, known := s.resolveLeaseFor(ctx, lease)
	if !known {
		return
	}
	agentID := b.AgentID
	if agentID == "" {
		agentID = callerAgentHeader(ctx)
	}
	body, mErr := json.Marshal(map[string]string{"refused": err.Error()})
	if mErr != nil {
		return
	}
	if _, wErr := s.Ledger.Writer.Record(ctx, domain.LedgerRecord{
		Kind:        domain.LedgerToolResult,
		Provenance:  s.provenanceOfBinding(ctx, b),
		ToolName:    domain.CompletionToolName,
		Writer:      domain.AgentPrincipal(agentID),
		ContentType: "application/json",
		Body:        body,
	}); wErr != nil {
		slog.WarnContext(ctx, "ENGINE-REQ-1: refused completion not recorded to the ledger",
			"agent", agentID, "err", wErr)
	}
}
