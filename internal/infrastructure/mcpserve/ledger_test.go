package mcpserve

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/cambrian-sh/core/domain"
)

// fakeLedger records what the endpoint hands the run ledger writer.
type fakeLedger struct {
	mu   sync.Mutex
	recs []domain.LedgerRecord
	err  error
	ctxs []context.Context
}

func (l *fakeLedger) Record(ctx context.Context, rec domain.LedgerRecord) (domain.LedgerEntry, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recs = append(l.recs, rec)
	l.ctxs = append(l.ctxs, ctx)
	return domain.LedgerEntry{ID: "led_fake"}, l.err
}

// citingTool stands in for a published object read: like authz.ScopedObjects,
// it cites what it answered into the collector on its context.
type citingTool struct {
	cite   []domain.LedgerReadCitation
	result domain.PublishedToolResult
	err    error
}

func (c citingTool) Invoke(ctx context.Context, _ json.RawMessage) (domain.PublishedToolResult, error) {
	for _, ct := range c.cite {
		domain.CiteRead(ctx, ct)
	}
	return c.result, c.err
}

func readTool(name string, h domain.PublishedToolHandler) domain.PublishedToolEntry {
	return domain.PublishedToolEntry{Owner: "test", Handler: h, Tool: domain.PublishedTool{
		Name: name, InputSchema: []byte(`{"type":"object"}`), Effects: []domain.ToolEffect{domain.EffectRead}, ReadOnly: true,
	}}
}

func heldBackCite() domain.LedgerReadCitation {
	return domain.LedgerReadCitation{Read: domain.CitedReadGetObject, Namespace: "ns", At: time.Now().UTC(),
		View: domain.ObjectViewObserved, EntityIDs: []string{"machine/M0"}}
}

// ENG-2714: an external agent's object read over the endpoint reaches the run
// ledger with its read citations and the caller as writer — the entry the
// ledger's citation observers (premium's exposure watch) are handed.
func TestEndpoint_ObjectReadIsRecordedWithItsCitations(t *testing.T) {
	t.Parallel()
	led := &fakeLedger{}
	session := serve(t, Options{Ledger: led, Surface: domain.PublishedToolSurface{
		readTool("get_object", citingTool{cite: []domain.LedgerReadCitation{heldBackCite()},
			result: domain.PublishedToolResult{Text: "M0", Structured: map[string]any{"entity_id": "machine/M0"}}}),
	}}, "token-aaaa")
	res, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "get_object",
		Arguments: map[string]any{"entity_id": "machine/M0"}})
	if err != nil || res.IsError {
		t.Fatalf("call: %v %+v", err, res)
	}
	if len(led.recs) != 1 {
		t.Fatalf("ledger records = %d, want 1", len(led.recs))
	}
	rec := led.recs[0]
	if rec.Kind != domain.LedgerToolResult || rec.ToolName != "get_object" || rec.Writer.String() != "agent:mcp:ci-bot" {
		t.Fatalf("record = kind %q tool %q writer %q", rec.Kind, rec.ToolName, rec.Writer.String())
	}
	if len(rec.Citations) != 1 || rec.Citations[0].EntityIDs[0] != "machine/M0" {
		t.Fatalf("citations = %+v", rec.Citations)
	}
	// ENG-2827: the entry names the MCP surface, so the exposure watch counts
	// it whatever the principal kind.
	if rec.Surface != domain.LedgerSurfaceMCP {
		t.Fatalf("surface = %q, want %q", rec.Surface, domain.LedgerSurfaceMCP)
	}
	if string(rec.Body) != `{"entity_id":"machine/M0"}` || rec.ContentType != "application/json" {
		t.Fatalf("body = %s (%s)", rec.Body, rec.ContentType)
	}
	if string(rec.ArgsJSON) != `{"entity_id":"machine/M0"}` {
		t.Fatalf("args = %s", rec.ArgsJSON)
	}
	if rec.Provenance.StepIndex != -1 {
		t.Fatalf("provenance = %+v, want the context's (no run, step -1)", rec.Provenance)
	}
	// The write outlives the request: a hang-up after the read keeps the record.
	if led.ctxs[0].Done() != nil {
		t.Fatal("the ledger write runs under a cancellable context")
	}
}

// A call that read no objects is recorded too, with no citations: every MCP
// call is in the run ledger, as an agent's call is (ENGINE-REQ-54, CAMBR-DF207).
// The endpoint's own audit (ADR-0126 D6) stays the receipt beside it.
func TestEndpoint_CallWithoutObjectReadsIsRecordedWithoutCitations(t *testing.T) {
	t.Parallel()
	led := &fakeLedger{}
	session := serve(t, Options{Ledger: led, Surface: domain.PublishedToolSurface{
		readTool("search_memory", citingTool{result: domain.PublishedToolResult{Text: "none"}}),
	}}, "token-aaaa")
	if _, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "search_memory"}); err != nil {
		t.Fatal(err)
	}
	if len(led.recs) != 1 {
		t.Fatalf("ledger records = %d, want 1", len(led.recs))
	}
	if r := led.recs[0]; r.ToolName != "search_memory" || len(r.Citations) != 0 || string(r.Body) != "none" {
		t.Fatalf("the entry must name the call, cite nothing and keep the answer: %+v", r)
	}
}

// A failed call that still read objects is recorded with the error it
// answered; a failed ledger write never fails the call.
func TestEndpoint_LedgerFailureNeverFailsTheCall(t *testing.T) {
	t.Parallel()
	led := &fakeLedger{err: errors.New("store down")}
	session := serve(t, Options{Ledger: led, Surface: domain.PublishedToolSurface{
		readTool("list_objects", citingTool{cite: []domain.LedgerReadCitation{heldBackCite()},
			result: domain.PublishedToolResult{Text: "one row"}}),
		readTool("get_object", citingTool{cite: []domain.LedgerReadCitation{heldBackCite()}, err: errors.New("refused: bad kind")}),
	}}, "token-aaaa")
	res, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "list_objects"})
	if err != nil || res.IsError {
		t.Fatalf("the call failed with the ledger: %v %+v", err, res)
	}
	res, err = session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "get_object"})
	if err != nil || !res.IsError {
		t.Fatalf("the handler error did not reach the caller: %v %+v", err, res)
	}
	if len(led.recs) != 2 || string(led.recs[0].Body) != "one row" || led.recs[0].ContentType != "text/plain" ||
		string(led.recs[1].Body) != `{"error":"refused: bad kind"}` {
		t.Fatalf("records = %+v", led.recs)
	}
}

// No ledger (off, or not wired) is legal: the call answers, nothing is written.
func TestEndpoint_NoLedgerStillAnswers(t *testing.T) {
	t.Parallel()
	session := serve(t, Options{Surface: domain.PublishedToolSurface{
		readTool("get_object", citingTool{cite: []domain.LedgerReadCitation{heldBackCite()}, result: domain.PublishedToolResult{Text: "M0"}}),
	}}, "token-aaaa")
	res, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{Name: "get_object"})
	if err != nil || res.IsError {
		t.Fatalf("call: %v %+v", err, res)
	}
}
