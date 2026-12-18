package mcpserve

import (
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/cambrian-sh/core/domain"
)

// ENGINE-REQ-54: A tool call over MCP shall pass the same grants, guards,
// ledger and rate limit as a call from an agent.
//
// Given the MCP endpoint is on and a client with a named credential
// When the client calls search_memory 500 times in one second
// Then calls over the limit are refused
// And each accepted call is in the run ledger
//
// Real path: the MCP endpoint handler (NewHandler) with the run-ledger writer,
// reached over streamable HTTP with the client's named credential. The
// refusal half is the per-client concurrency cap (middleware.go); this test
// checks the ledger half.
//
// Scenario: ENGINE-REQ-54 MCP call is recorded and limited
// CAMBR-DF207: a search_memory call over the MCP endpoint is not in the run ledger
func TestEndpoint_EveryAcceptedCallIsInTheRunLedger(t *testing.T) {
	t.Parallel()
	led := &fakeLedger{}
	session := serve(t, Options{Ledger: led, Surface: domain.PublishedToolSurface{
		readTool("search_memory", citingTool{result: domain.PublishedToolResult{Text: "two passages"}}),
	}}, "token-aaaa")
	const calls = 20
	accepted := 0
	for i := 0; i < calls; i++ {
		res, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "search_memory",
			Arguments: map[string]any{"query": "supplier audit"}})
		if err == nil && !res.IsError {
			accepted++
		}
	}
	if accepted == 0 {
		t.Fatal("no call was accepted; the test means nothing")
	}
	led.mu.Lock()
	defer led.mu.Unlock()
	if len(led.recs) != accepted {
		t.Fatalf("the run ledger holds %d entries for %d accepted search_memory calls", len(led.recs), accepted)
	}
	for _, r := range led.recs {
		if r.ToolName != "search_memory" || r.Surface != domain.LedgerSurfaceMCP || r.Writer.ID == "" {
			t.Fatalf("ledger entry does not name the call, the surface and the client: %+v", r)
		}
	}
}
