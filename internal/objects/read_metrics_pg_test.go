package objects_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// readSink keeps the reader's samples (a domain.ObjectReadRecorder).
type readSink struct {
	mu    sync.Mutex
	reads []domain.ObjectReadSample
	stmts []domain.ObjectReadStatementSample
}

func (s *readSink) Enabled(context.Context) bool { return true }
func (s *readSink) RecordObjectRead(_ context.Context, x domain.ObjectReadSample) {
	s.mu.Lock()
	s.reads = append(s.reads, x)
	s.mu.Unlock()
}
func (s *readSink) RecordObjectReadStatement(_ context.Context, x domain.ObjectReadStatementSample) {
	s.mu.Lock()
	s.stmts = append(s.stmts, x)
	s.mu.Unlock()
}

// last is the newest read sample.
func (s *readSink) last() domain.ObjectReadSample {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads[len(s.reads)-1]
}

// ENG-2693 on the real read path: GetObject, GetObject as of T, ListObjects and
// the batched read each hand one sample under their shape and view; the as-of
// reads count the candidates handed to the winner choice and time each history
// statement family; a restricted reader is handed fewer candidates than an
// unrestricted one (the fence runs before the candidates reach Go — the
// difference is what the read benchmark reports as rows removed by the access
// check, ENG-2691).
func TestPg_ReadMetrics_RecordedOnTheRealReadPath(t *testing.T) {
	e := newLPEnv(t, "lptest-readmetrics")
	e.seedEvidence("met-")
	e.mustObserve("lporder/o1", "total", num(100), 0, fixtureEvidenceID("met-north"), "a1")
	e.mustObserve("lporder/o1", "status", txt("open"), 0, fixtureEvidenceID("met-south"), "a2")
	e.mustObserve("lporder/o1", "status", txt("shipped"), time.Hour, fixtureEvidenceID("met-south"), "a3")

	sink := &readSink{}
	r := objects.NewReader(e.pool, e.onto, e.onto, objects.WithReadRecorder(sink))
	ctx := e.ctx
	at := time.Now().UTC().Add(time.Hour) // observed counts rows applied by T: now, not the event time
	observed := domain.ObjectAsOf{At: at, View: domain.ObjectViewObserved}
	label := func(x domain.ObjectReadSample) string {
		return x.Shape + "/" + x.View + "/" + x.Kind + "/" + x.Namespace + "/" + x.Outcome
	}

	if _, err := r.Get(ctx, domain.ScopeMaintenance, e.ns, "lporder/o1"); err != nil {
		t.Fatal(err)
	}
	if got := label(sink.last()); got != "point/current/lporder/"+e.ns+"/ok" {
		t.Errorf("Get: %s", got)
	}
	if _, err := r.Get(ctx, domain.ScopeMaintenance, e.ns, "lporder/nope"); err == nil {
		t.Fatal("unknown object found")
	}
	if got := label(sink.last()); got != "point/current/lporder/"+e.ns+"/not_found" {
		t.Errorf("Get not found: %s", got)
	}
	stmts0 := len(sink.stmts)
	if _, err := r.GetAsOf(ctx, domain.ScopeMaintenance, e.ns, "lporder/o1", observed); err != nil {
		t.Fatal(err)
	}
	full := sink.last()
	if label(full) != "point/observed/lporder/"+e.ns+"/ok" {
		t.Errorf("GetAsOf: %s", label(full))
	}
	families := map[string]domain.ObjectReadStatementSample{}
	for _, s := range sink.stmts[stmts0:] {
		families[s.Family] = s
		if s.Shape != "point" || s.View != domain.ObjectViewObserved || s.Duration < 0 {
			t.Errorf("statement sample %+v", s)
		}
	}
	for _, f := range []string{"observations", "items", "mints", "links", "erased"} {
		if _, ok := families[f]; !ok {
			t.Errorf("no %s statement sample; got %+v", f, families)
		}
	}
	if families["observations"].Rows != full.Candidates-families["items"].Rows {
		t.Errorf("observation rows %d, candidates %d, item rows %d", families["observations"].Rows, full.Candidates, families["items"].Rows)
	}
	if _, err := r.GetAsOf(ctx, northOnly, e.ns, "lporder/o1", observed); err != nil {
		t.Fatal(err)
	}
	north := sink.last()
	if full.Candidates < 2 || north.Candidates < 1 || north.Candidates >= full.Candidates {
		t.Errorf("candidates handed to the winner choice: unrestricted %d, north-only %d; want 0 < north < unrestricted", full.Candidates, north.Candidates)
	}
	if _, err := r.List(ctx, domain.ScopeMaintenance, domain.ObjectsQuery{Namespace: e.ns, Kind: lpOrder}); err != nil {
		t.Fatal(err)
	}
	if got := label(sink.last()); got != "list/current/lporder/"+e.ns+"/ok" {
		t.Errorf("List: %s", got)
	}
	if _, err := r.Batch(ctx, domain.ScopeMaintenance, domain.ObjectsBatchRequest{Namespace: e.ns, View: domain.ObjectViewReconstructed,
		Pairs: []domain.ObjectAsOfPair{{EntityID: "lporder/o1", At: at}}}); err != nil {
		t.Fatal(err)
	}
	if got := label(sink.last()); got != "batch/reconstructed/lporder/"+e.ns+"/ok" {
		t.Errorf("Batch: %s", got)
	}
}
