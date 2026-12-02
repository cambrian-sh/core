package asofpg_test

import (
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-3359: the history-load read counts, per source and property of a kind,
// the observations in force whose evidence is a declared history load, with
// their event-time span. A live row, a row of another source, a row of
// another kind, a retired row and a row the reader may not see add nothing.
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
	e.observe(ns, aoCust+"/C-1", "segment", txt("smb"), t1, hist, "c1-segment", nil)

	q := domain.ObjectHistoryLoadQuery{Namespace: ns, Kind: aoOrder, Sources: []string{"ingress:board-log"}}
	got, err := e.reader.HistoryLoads(e.ctx, aoReader, q)
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.ObjectHistoryLoad{
		{Source: "ingress:board-log", Property: "qty", Values: 3, First: t1, Last: t3},
		{Source: "ingress:board-log", Property: "status", Values: 1, First: t2, Last: t2},
	}
	if !sameLoads(got, want) {
		t.Fatalf("restricted reader: %+v\nwant %+v", got, want)
	}

	// Unrestricted: the hidden row counts and moves the first event time.
	got, err = e.reader.HistoryLoads(e.ctx, &domain.TagPredicate{Bypass: true}, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Property != "qty" || got[0].Values != 4 || !got[0].First.Equal(base) {
		t.Fatalf("unrestricted reader: %+v, want qty 4 values from %s", got, base)
	}

	// Two sources, one of them with no history load at all.
	q.Sources = []string{"ingress:board-other", "ingress:nothing"}
	got, err = e.reader.HistoryLoads(e.ctx, aoReader, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Source != "ingress:board-other" || got[0].Values != 1 {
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
	if got, err := e.reader.HistoryLoads(e.ctx, aoReader, domain.ObjectHistoryLoadQuery{Namespace: ns, Kind: aoOrder}); err != nil || len(got) != 0 {
		t.Fatalf("no sources: %+v %v, want nothing", got, err)
	}
}

func sameLoads(a, b []domain.ObjectHistoryLoad) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Source != b[i].Source || a[i].Property != b[i].Property || a[i].Values != b[i].Values ||
			!a[i].First.Equal(b[i].First) || !a[i].Last.Equal(b[i].Last) {
			return false
		}
	}
	return true
}
