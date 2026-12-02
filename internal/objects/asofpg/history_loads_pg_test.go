package asofpg_test

import (
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-3359, ENG-3367: the history-load read counts, per source and property
// of a kind, the observations in force and those whose evidence is a declared
// history load, with the latter's event-time span. A live row counts in the
// total only; a row of another kind, a retired row and a row the reader may
// not see add nothing. With no source named it lists every source holding
// values of the kind, a source with live values only among them.
func TestPg_ENG3359_HistoryLoadsCountsDeclaredHistoryRowsAsTheReader(t *testing.T) {
	e := newAOEnv(t, "ao-hlsum")
	ns := "ao-hlsum"
	base := time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Second)
	learned := base.Add(48 * time.Hour)
	pub := []string{"public"}
	markHistory := func(ids ...domain.EvidenceID) {
		t.Helper()
		for _, id := range ids {
			if _, err := e.pool.Exec(e.ctx, `UPDATE evidence SET history_load = TRUE WHERE id = evidence_id_key($1)`, string(id)); err != nil {
				t.Fatal(err) // fixture: the capture of a history-lane delivery sets it (TestPg_ENG3262_CaptureMarksAHistoryLoad)
			}
		}
	}
	hist := e.evidence(ns, ns+"-hist", "ingress:board-log", pub, learned)
	hidden := e.evidence(ns, ns+"-hidden", "ingress:board-log", []string{"hr"}, learned)
	live := e.evidence(ns, ns+"-live", "ingress:board-log", pub, learned)
	other := e.evidence(ns, ns+"-other", "ingress:board-other", pub, learned)
	liveOnly := e.evidence(ns, ns+"-liveonly", "ingress:board-liveonly", pub, learned)
	markHistory(hist, hidden, other)

	t1, t2, t3 := base.Add(time.Hour), base.Add(2*time.Hour), base.Add(5*time.Hour)
	e.observe(ns, aoOrder+"/H-1", "qty", num(1), t1, hist, "h1-qty-1", nil)
	e.observe(ns, aoOrder+"/H-1", "qty", num(2), t2, hist, "h1-qty-2", nil)
	e.observe(ns, aoOrder+"/H-2", "qty", num(3), t3, hist, "h2-qty-3", nil)
	e.observe(ns, aoOrder+"/H-2", "status", txt("open"), t2, hist, "h2-status", nil)
	e.observe(ns, aoOrder+"/H-3", "qty", num(9), base.Add(30*time.Hour), hist, "h3-qty-retired", nil)
	e.retire(ns, "h3-qty-retired", domain.RetireSuperseded)
	e.observe(ns, aoOrder+"/H-4", "qty", num(4), base, hidden, "h4-qty-hidden", nil)
	e.observe(ns, aoOrder+"/L-1", "qty", num(5), base.Add(40*time.Hour), live, "l1-qty-live", nil)
	e.observe(ns, aoOrder+"/O-1", "qty", num(6), t1, other, "o1-qty-other", nil)
	e.observe(ns, aoOrder+"/V-1", "qty", num(7), t2, liveOnly, "v1-qty-liveonly", nil)
	e.observe(ns, aoCust+"/C-1", "segment", txt("smb"), t1, hist, "c1-segment", nil)

	q := domain.ObjectHistoryLoadQuery{Namespace: ns, Kind: aoOrder, Sources: []string{"ingress:board-log"}}
	got, err := e.reader.HistoryLoads(e.ctx, aoReader, q)
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.ObjectHistoryLoad{
		{Source: "ingress:board-log", Property: "qty", Total: 4, Values: 3, First: t1, Last: t3},
		{Source: "ingress:board-log", Property: "status", Total: 1, Values: 1, First: t2, Last: t2},
	}
	if !sameLoads(got, want) {
		t.Fatalf("restricted reader: %+v\nwant %+v", got, want)
	}

	// Unrestricted: the hidden row counts and moves the first event time.
	got, err = e.reader.HistoryLoads(e.ctx, &domain.TagPredicate{Bypass: true}, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Property != "qty" || got[0].Values != 4 || got[0].Total != 5 || !got[0].First.Equal(base) {
		t.Fatalf("unrestricted reader: %+v, want qty 4 values from %s", got, base)
	}

	// Two sources, one of them with no history load at all.
	q.Sources = []string{"ingress:board-other", "ingress:nothing"}
	got, err = e.reader.HistoryLoads(e.ctx, aoReader, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Source != "ingress:board-other" || got[0].Values != 1 || got[0].Total != 1 {
		t.Fatalf("other source: %+v", got)
	}

	// The other kind's values belong to that kind only.
	got, err = e.reader.HistoryLoads(e.ctx, aoReader, domain.ObjectHistoryLoadQuery{Namespace: ns, Kind: aoCust, Sources: []string{"ingress:board-log"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Property != "segment" || got[0].Values != 1 {
		t.Fatalf("customer kind: %+v", got)
	}

	if _, err := e.reader.HistoryLoads(e.ctx, nil, q); !errors.Is(err, domain.ErrQueryScopeMissing) {
		t.Fatalf("no scope: %v, want ErrQueryScopeMissing", err)
	}
	if _, err := e.reader.HistoryLoads(e.ctx, aoReader, domain.ObjectHistoryLoadQuery{Namespace: ns, Kind: "nosuchkind", Sources: q.Sources}); err == nil {
		t.Fatal("an undeclared kind was read")
	}
	// No source named: every source holding values of the kind.
	got, err = e.reader.HistoryLoads(e.ctx, aoReader, domain.ObjectHistoryLoadQuery{Namespace: ns, Kind: aoOrder})
	if err != nil {
		t.Fatal(err)
	}
	want = []domain.ObjectHistoryLoad{
		{Source: "ingress:board-liveonly", Property: "qty", Total: 1},
		{Source: "ingress:board-log", Property: "qty", Total: 4, Values: 3, First: t1, Last: t3},
		{Source: "ingress:board-log", Property: "status", Total: 1, Values: 1, First: t2, Last: t2},
		{Source: "ingress:board-other", Property: "qty", Total: 1, Values: 1, First: t1, Last: t1},
	}
	if !sameLoads(got, want) {
		t.Fatalf("every source: %+v; want %+v", got, want)
	}
}

func sameLoads(a, b []domain.ObjectHistoryLoad) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Source != b[i].Source || a[i].Property != b[i].Property || a[i].Values != b[i].Values || a[i].Total != b[i].Total ||
			!a[i].First.Equal(b[i].First) || !a[i].Last.Equal(b[i].Last) {
			return false
		}
	}
	return true
}
