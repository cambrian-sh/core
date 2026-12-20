package ledger

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// CAMBR-DF94: the egress refusals a call's record carries are on the stored
// entry, and readable with it.
func TestRecorder_CarriesTheEgressRefusals(t *testing.T) {
	store := newMem()
	r := NewRecorder(store, nil, RecorderConfig{})
	refused := []domain.LedgerEgressRefusal{{Server: "fetcher", Target: "other.example.net:443",
		Reason: "not in the declared allowlist", At: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}}
	e, err := r.Record(context.Background(), domain.LedgerRecord{Kind: domain.LedgerToolResult,
		Provenance: domain.LedgerProvenance{RunID: "r", StepIndex: -1}, ToolName: "mcp:fetcher/fetch", ArgsJSON: []byte(`{}`),
		Writer: domain.AgentPrincipal("analyst"), EgressRefused: refused, ContentType: "application/json", Body: []byte(`{"status":403}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(e.EgressRefused, refused) {
		t.Fatalf("entry egress refusals = %+v, want %+v", e.EgressRefused, refused)
	}
	got, err := store.Get(context.Background(), e.ID)
	if err != nil || got == nil || !reflect.DeepEqual(got.EgressRefused, refused) {
		t.Fatalf("stored entry: %+v %v", got, err)
	}
}
