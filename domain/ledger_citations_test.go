package domain

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
)

// The collector: a context without one cites nowhere; one opened collects in
// order, concurrently; a nested collector sees only its own reads.
func TestReadCitations_Collector(t *testing.T) {
	CiteRead(context.Background(), LedgerReadCitation{Read: "x"}) // no collector: a no-op
	var nilRC *ReadCitations
	if nilRC.Citations() != nil {
		t.Fatal("a nil collector must report nothing")
	}
	ctx, rc := WithReadCitations(context.Background())
	if rc.Citations() != nil {
		t.Fatal("an empty collector must report nil")
	}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); CiteRead(ctx, LedgerReadCitation{Read: CitedReadGetObject}) }()
	}
	wg.Wait()
	if got := len(rc.Citations()); got != 50 {
		t.Fatalf("collected %d citations, want 50", got)
	}
	inner, innerRC := WithReadCitations(ctx)
	CiteRead(inner, LedgerReadCitation{Read: CitedReadSeries})
	if len(innerRC.Citations()) != 1 || len(rc.Citations()) != 50 {
		t.Fatal("a nested collector must take its own reads only")
	}
}

// A point read cites the as-of answer's time, view and bound and the stated
// revisions (deduplicated, sorted, zero = unknown dropped); a current read is
// view observed at the read time with no bound.
func TestObjectViewCitation(t *testing.T) {
	readAt := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	at := readAt.Add(-48 * time.Hour)
	v := ObjectView{EntityID: "order/O1", Namespace: "ns",
		Properties: []ObjectProperty{
			{Property: "amount", Source: "ingress:shop", MappingRevision: 2},
			{Property: "status", Source: "ingress:crm", MappingRevision: 1},
			{Property: "qty", Source: "ingress:shop", MappingRevision: 2},
			{Property: "note", Source: "agent", MappingRevision: 0},
		},
		Extras: []ObjectProperty{{Property: "x", Source: "ingress:shop", MappingRevision: 1}},
		AsOf:   &ObjectAsOfAnswer{At: at, View: ObjectViewReconstructed, Bound: ObjectBoundPoint}}
	c := ObjectViewCitation("", v, readAt)
	want := LedgerReadCitation{Read: CitedReadGetObject, Namespace: "ns", At: at, View: ObjectViewReconstructed,
		Bound: ObjectBoundPoint, EntityIDs: []string{"order/O1"}, MappingRevisions: []LedgerCitedRevision{
			{Source: "ingress:crm", Revision: 1}, {Source: "ingress:shop", Revision: 1}, {Source: "ingress:shop", Revision: 2}}}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("as-of citation =\n%+v\nwant\n%+v", c, want)
	}
	v.AsOf = nil
	v.Namespace = ""
	c = ObjectViewCitation("ns2", v, readAt)
	if c.At != readAt || c.View != ObjectViewObserved || c.Bound != "" || c.Namespace != "ns2" {
		t.Fatalf("current citation = %+v, want observed at the read time in ns2", c)
	}
}

// A list page cites its rows (capped); a grouped answer names no object.
func TestObjectsResultCitation(t *testing.T) {
	readAt := time.Now().UTC()
	rows := make([]ObjectRow, CitationMaxEntities+5)
	for i := range rows {
		rows[i].EntityID = "o/" + string(rune('a'+i%26))
	}
	c := ObjectsResultCitation(ObjectsQuery{Namespace: "ns"}, ObjectsResult{Rows: rows,
		AsOf: &ObjectAsOfAnswer{At: readAt.Add(-time.Hour), View: ObjectViewObserved, Bound: ObjectBoundEntities}}, readAt)
	if len(c.EntityIDs) != CitationMaxEntities || c.Bound != ObjectBoundEntities || c.Read != CitedReadListObjects {
		t.Fatalf("list citation: %d ids, bound %q", len(c.EntityIDs), c.Bound)
	}
	if c := ObjectsResultCitation(ObjectsQuery{}, ObjectsResult{Groups: []ObjectGroup{{}}}, readAt); len(c.EntityIDs) != 0 {
		t.Fatalf("a grouped answer cited objects: %v", c.EntityIDs)
	}
}

// A batch page cites the pairs found, at the latest of their times, with the
// revisions their properties state.
func TestBatchCitation(t *testing.T) {
	t1 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	t2 := t1.Add(24 * time.Hour)
	res := ObjectsBatchResult{View: ObjectViewObserved, Items: []ObjectsBatchItem{
		{EntityID: "o/1", At: t1, Found: true, Properties: []ObjectProperty{{Source: "ingress:a", MappingRevision: 3}}},
		{EntityID: "o/2", At: t2, Found: false},
		{EntityID: "o/3", At: t1, Found: true},
	}}
	c := BatchCitation(ObjectsBatchRequest{Namespace: "ns"}, res, time.Now())
	if c.At != t2 || c.View != ObjectViewObserved || !reflect.DeepEqual(c.EntityIDs, []string{"o/1", "o/3"}) ||
		!reflect.DeepEqual(c.MappingRevisions, []LedgerCitedRevision{{Source: "ingress:a", Revision: 3}}) {
		t.Fatalf("batch citation = %+v", c)
	}
	readAt := time.Now().UTC()
	if c := BatchCitation(ObjectsBatchRequest{View: ObjectViewReconstructed}, ObjectsBatchResult{}, readAt); c.At != readAt || c.View != ObjectViewReconstructed {
		t.Fatalf("empty batch citation = %+v", c)
	}
}

type citingHandler struct{}

func (citingHandler) Execute(ctx context.Context, call ToolCall) ([]byte, error) {
	CiteRead(ctx, LedgerReadCitation{Read: CitedReadGetObject, Namespace: "ns", View: ObjectViewObserved,
		EntityIDs: []string{"order/O1"}})
	return []byte(`{"ok":true}`), nil
}

// ADR-0161 D10: what a tool's handler read through the seam reaches the ledger
// record of its result; a call that read nothing records no citation.
func TestExecute_RecordsTheReadsAToolCited(t *testing.T) {
	reg := NewInMemoryToolRegistry()
	reg.Register(SystemTool{Name: "mcp:x/read", Effects: []ToolEffect{EffectRead}})
	reg.Register(SystemTool{Name: "mcp:x/plain", Effects: []ToolEffect{EffectRead}})
	led := &artifactCheckLedger{}
	e, err := NewToolExecutor(
		ToolExecutorControls{Registry: reg, Grants: NewInMemoryGrantsStore(), Authz: AllowAllAuthorizer{}, Unrestricted: true},
		ToolExecutor{MCPHandler: routeHandler{"mcp:x/read": citingHandler{}, "mcp:x/plain": artifactsClaimingHandler{}}, Ledger: led})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"mcp:x/read", "mcp:x/plain"} {
		if r := e.Execute(context.Background(), ToolCallRequest{AgentID: "a", ToolName: tool, ArgsJSON: []byte(`{}`)}); r.Denied || r.Error != "" {
			t.Fatalf("%s: %+v", tool, r)
		}
	}
	if len(led.recs) != 2 {
		t.Fatalf("ledger records: %d", len(led.recs))
	}
	if c := led.recs[0].Citations; len(c) != 1 || c[0].EntityIDs[0] != "order/O1" {
		t.Fatalf("the reading call's record carries citations %+v", c)
	}
	if c := led.recs[1].Citations; c != nil {
		t.Fatalf("a call that read nothing carries citations %+v", c)
	}
}

type routeHandler map[string]ToolHandler

func (r routeHandler) Execute(ctx context.Context, call ToolCall) ([]byte, error) {
	return r[call.ToolName].Execute(ctx, call)
}
