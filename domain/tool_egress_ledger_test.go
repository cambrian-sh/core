package domain

import (
	"context"
	"errors"
	"testing"
)

// egressNotingHandler stands in for the MCP handler: while the call runs, the
// server's proxy refused a connection, and the handler notes it.
type egressNotingHandler struct{ err error }

func (h egressNotingHandler) Execute(ctx context.Context, _ ToolCall) ([]byte, error) {
	NoteEgressRefusals(ctx, LedgerEgressRefusal{Server: "fetcher", Target: "other.example.net:443", Reason: "not declared"})
	if h.err != nil {
		return nil, h.err
	}
	return []byte(`{"status":403}`), nil
}

// CAMBR-DF94: the refusals a handler notes during a call are recorded with the
// call's run-ledger entry, for a call that returned and for one that failed.
func TestToolExecutor_EgressRefusalsGoToTheCallsLedgerEntry(t *testing.T) {
	for name, herr := range map[string]error{"returned": nil, "failed": errors.New("server error")} {
		t.Run(name, func(t *testing.T) {
			reg := NewInMemoryToolRegistry()
			reg.Register(SystemTool{Name: "mcp:fetcher/fetch", Effects: []ToolEffect{EffectRead}})
			led := &recordingLedger{}
			e, err := NewToolExecutor(
				ToolExecutorControls{Registry: reg, Grants: grantStore("analyst", ToolGrant{Tool: "mcp:fetcher/fetch"}), Authz: AllowAllAuthorizer{}},
				ToolExecutor{MCPHandler: egressNotingHandler{err: herr}, Ledger: led, InlineThreshold: 1 << 20})
			if err != nil {
				t.Fatal(err)
			}
			ctx := WithLedgerProvenance(context.Background(), LedgerProvenance{ConversationID: "c", TurnID: "m", RunID: "r", StepIndex: 1, Owner: "alice"})
			e.Execute(ctx, ToolCallRequest{AgentID: "analyst", ToolName: "mcp:fetcher/fetch", ArgsJSON: []byte(`{}`)})
			if len(led.recs) != 1 {
				t.Fatalf("ledger records = %d, want 1", len(led.recs))
			}
			got := led.recs[0].EgressRefused
			if len(got) != 1 || got[0].Target != "other.example.net:443" || got[0].Server != "fetcher" {
				t.Fatalf("the call's entry holds %+v, want the refusal of other.example.net:443", got)
			}
		})
	}
	// Without a collector on the context, noting is a no-op.
	NoteEgressRefusals(context.Background(), LedgerEgressRefusal{Target: "x:1"})
	var none *EgressRefusals
	if none.Refusals() != nil {
		t.Fatal("a nil collector returned refusals")
	}
}
