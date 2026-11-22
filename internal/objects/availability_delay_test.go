package objects

import (
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2677: the estimate option's delays fold into the internal view and read
// back canonically; the property entry wins over the source's; events and
// views without delays render as before.
func TestAvailabilityDelays_FoldReadBackAndRender(t *testing.T) {
	v, err := historyViewWithDelays(domain.ObjectViewKnown, domain.ObjectUnrecordedEstimate, []domain.ObjectAvailabilityDelay{
		{Source: "erp", Property: "qty", Delay: 90 * time.Second}, {Source: "erp", Delay: time.Hour}})
	if err != nil {
		t.Fatal(err)
	}
	if viewBase(v) != viewKnownEstimate || !isKnownView(v) {
		t.Fatalf("view %q: base %q", v, viewBase(v))
	}
	if pub, unrec := publicView(v); pub != domain.ObjectViewKnown || unrec != domain.ObjectUnrecordedEstimate {
		t.Fatalf("public view = %q/%q", pub, unrec)
	}
	same, _ := historyViewWithDelays(domain.ObjectViewKnown, domain.ObjectUnrecordedEstimate, []domain.ObjectAvailabilityDelay{
		{Source: "erp", Delay: time.Hour}, {Source: "erp", Property: "qty", Delay: 90 * time.Second}})
	if same != v {
		t.Fatalf("the fold is not canonical: %q vs %q", same, v)
	}
	es := viewDelays(v)
	if d := delayOf(es, "erp", "qty"); d != 90*time.Second {
		t.Errorf("erp/qty = %v", d)
	}
	if d := delayOf(es, "erp", "status"); d != time.Hour {
		t.Errorf("erp/status = %v", d)
	}
	if d := delayOf(es, "crm", "qty"); d != 0 {
		t.Errorf("crm/qty = %v", d)
	}
	if got := knownCountsFrom("o", v); !strings.Contains(got, "90000000 microseconds") || !strings.Contains(got, "o.logical_source") {
		t.Errorf("observation counts-from = %s", got)
	}
	if got := knownCountsFrom(eventAlias, v); got != knownCountsFrom(eventAlias, viewKnownEstimate) {
		t.Errorf("an event must not be delayed: %s", got)
	}
	if plain, _ := historyViewWithDelays(domain.ObjectViewKnown, domain.ObjectUnrecordedEstimate, nil); plain != viewKnownEstimate {
		t.Errorf("no delays = %q", plain)
	}
	if sqlText("er'p") != "'er''p'" {
		t.Errorf("sqlText = %s", sqlText("er'p"))
	}
	learned := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	ev := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ka, basis := knownOf(Candidate{Source: "erp", Predicate: "qty", At: ev, AppliedAt: learned}, ev.Add(24*time.Hour), v)
	if basis != domain.KnownBasisEstimated || !ka.Equal(ev.Add(90*time.Second)) {
		t.Errorf("knownOf = %v %s", ka, basis)
	}
}

// ENG-2677: the batched read's metric label is the base view, never the folded
// delay table, and "unknown" when the delays make the read refuse.
func TestAvailabilityDelays_BatchViewLabel(t *testing.T) {
	ok := domain.ObjectsBatchRequest{View: domain.ObjectViewKnown, Unrecorded: domain.ObjectUnrecordedEstimate,
		AvailabilityDelays: []domain.ObjectAvailabilityDelay{{Source: "erp", Delay: time.Hour}}}
	if got := batchView(ok); got != viewKnownEstimate {
		t.Fatalf("label %q; want %q", got, viewKnownEstimate)
	}
	bad := domain.ObjectsBatchRequest{View: domain.ObjectViewObserved,
		AvailabilityDelays: []domain.ObjectAvailabilityDelay{{Source: "erp", Delay: time.Hour}}}
	if got := batchView(bad); got != labelUnknown {
		t.Fatalf("label %q; want %q", got, labelUnknown)
	}
	if got := batchView(domain.ObjectsBatchRequest{View: domain.ObjectViewObserved}); got != domain.ObjectViewObserved {
		t.Fatalf("label %q; want %q", got, domain.ObjectViewObserved)
	}
}
