package ledger

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

type citeRecorder struct {
	mu   sync.Mutex
	seen []domain.LedgerEntry
}

func (c *citeRecorder) ObserveLedgerCitations(_ context.Context, e domain.LedgerEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen = append(c.seen, e)
}

// ADR-0165 D5 (ENG-2382): every entry recorded with read citations reaches
// the citation observers after it is stored, without its body; an entry with
// no citations, or one the store refused, does not.
func TestRecorder_CitationObserverHearsCitedEntries(t *testing.T) {
	obs := &citeRecorder{}
	store := newMem()
	r := NewRecorder(store, nil, RecorderConfig{Citations: obs})
	prov := domain.LedgerProvenance{RunID: "run-cite", StepIndex: 0}
	cite := domain.LedgerReadCitation{Read: domain.CitedReadListObjects, Namespace: "ns", At: time.Now().UTC(),
		View: domain.ObjectViewObserved, EntityIDs: []string{"machine/M1"}}
	e, err := r.Record(context.Background(), domain.LedgerRecord{Kind: domain.LedgerToolResult, Provenance: prov, ToolName: "list_objects",
		ArgsJSON: []byte(`{}`), Writer: domain.AgentPrincipal("analyst"), Citations: []domain.LedgerReadCitation{cite},
		ContentType: "application/json", Body: []byte(`{"rows":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Record(context.Background(), domain.LedgerRecord{Kind: domain.LedgerToolResult, Provenance: prov, ToolName: "calc",
		ArgsJSON: []byte(`{"x":1}`), Writer: domain.AgentPrincipal("analyst"), ContentType: "text/plain", Body: []byte("2")}); err != nil {
		t.Fatal(err)
	}
	if len(obs.seen) != 1 {
		t.Fatalf("observer heard %d entries, want only the cited one", len(obs.seen))
	}
	got := obs.seen[0]
	if got.ID != e.ID || got.ContentHash == "" || got.Writer != domain.AgentPrincipal("analyst").String() || len(got.Citations) != 1 || got.Body != nil {
		t.Fatalf("observed %+v", got)
	}
	if _, ok := store.rows[e.ID]; !ok {
		t.Fatal("the observer heard an entry before it was stored")
	}
}
