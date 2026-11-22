package asofpg_test

import (
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2677 (owner decision 2026-11-22, option a), through the REAL event
// store and the REAL reader: the batched read's estimate option takes a
// declared availability delay per source and property (ADR-0165 D1). Two
// history values without a recording time, learned long after T: value 1 at
// E-2d and value 2 at E-10m. With a 1h delay for the source's qty, value 2
// was not yet available at E, so the read picks value 1 (known at E-2d+1h,
// estimated) instead of returning value 2 for the dataset builder to drop.
func TestPg_BatchEstimateAppliesTheDeclaredAvailabilityDelay(t *testing.T) {
	ns := "ao-avdelay"
	e := newAOEnv(t, ns)
	cut := time.Now().UTC().Add(-30 * 24 * time.Hour).Truncate(time.Second)
	learned := time.Now().UTC() // a history fill: learned long after the cutoff
	o := aoOrder + "/O-AD"
	pub := []string{"public"}
	write := func(v float64, occurred time.Time, name string) {
		t.Helper()
		val := num(v)
		val.Predicate = "qty"
		ob := domain.Observation{NamespaceID: ns, EntityID: o, Predicate: "qty", Value: val, OccurredAt: occurred,
			EvidenceID: e.evidence(ns, ns+"-"+name, "erp", pub, learned), SourceRef: "k-ad-" + name}
		if _, err := e.events.RecordObservation(e.ctx, ob); err != nil {
			t.Fatal(err)
		}
	}
	v1At := cut.Add(-48 * time.Hour)
	write(1, v1At, "v1")
	write(2, cut.Add(-10*time.Minute), "v2")

	read := func(delays []domain.ObjectAvailabilityDelay) (domain.ObjectProperty, error) {
		t.Helper()
		res, err := e.reader.Batch(e.ctx, aoReader, domain.ObjectsBatchRequest{Namespace: ns, View: domain.ObjectViewKnown,
			Unrecorded: domain.ObjectUnrecordedEstimate, AvailabilityDelays: delays, Pairs: []domain.ObjectAsOfPair{{EntityID: o, At: cut}}})
		if err != nil {
			return domain.ObjectProperty{}, err
		}
		for _, p := range res.Items[0].Properties {
			if p.Property == "qty" {
				return p, nil
			}
		}
		return domain.ObjectProperty{}, nil
	}
	hour := time.Hour
	for _, c := range []struct {
		name   string
		delays []domain.ObjectAvailabilityDelay
		want   float64
	}{
		{"no delays: the newest value by event time", nil, 2},
		{"property delay 1h: value 2 not yet available", []domain.ObjectAvailabilityDelay{{Source: "erp", Property: "qty", Delay: hour}}, 1},
		{"source delay 1h", []domain.ObjectAvailabilityDelay{{Source: "erp", Delay: hour}}, 1},
		{"property entry wins over the source's", []domain.ObjectAvailabilityDelay{{Source: "erp", Delay: hour},
			{Source: "erp", Property: "qty", Delay: 5 * time.Minute}}, 2},
		{"another property's delay", []domain.ObjectAvailabilityDelay{{Source: "erp", Property: "status", Delay: hour}}, 2},
		{"another source's delay (quoted name)", []domain.ObjectAvailabilityDelay{{Source: "er'p", Property: "qty", Delay: hour}}, 2},
		{"delay 5m: value 2 available at E-5m", []domain.ObjectAvailabilityDelay{{Source: "erp", Property: "qty", Delay: 5 * time.Minute}}, 2},
	} {
		p, err := read(c.delays)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if p.Value.Number != c.want || p.KnownBasis != domain.KnownBasisEstimated {
			t.Errorf("%s: qty = %+v, want %v (estimated)", c.name, p, c.want)
		}
	}
	p, _ := read([]domain.ObjectAvailabilityDelay{{Source: "erp", Property: "qty", Delay: hour}})
	if !sameTime(p.KnownAt, v1At.Add(hour)) {
		t.Errorf("known_at = %v, want the event time plus the delay %v", p.KnownAt, v1At.Add(hour))
	}

	// The delays belong to the known view's estimate option and are checked.
	for name, req := range map[string]domain.ObjectsBatchRequest{
		"exclude option": {View: domain.ObjectViewKnown, AvailabilityDelays: []domain.ObjectAvailabilityDelay{{Source: "erp", Delay: hour}}},
		"observed view":  {View: domain.ObjectViewObserved, AvailabilityDelays: []domain.ObjectAvailabilityDelay{{Source: "erp", Delay: hour}}},
		"negative": {View: domain.ObjectViewKnown, Unrecorded: domain.ObjectUnrecordedEstimate,
			AvailabilityDelays: []domain.ObjectAvailabilityDelay{{Source: "erp", Delay: -hour}}},
		"twice": {View: domain.ObjectViewKnown, Unrecorded: domain.ObjectUnrecordedEstimate,
			AvailabilityDelays: []domain.ObjectAvailabilityDelay{{Source: "erp", Delay: hour}, {Source: "erp", Delay: 2 * hour}}},
	} {
		req.Namespace, req.Pairs = ns, []domain.ObjectAsOfPair{{EntityID: o, At: cut}}
		if _, err := e.reader.Batch(e.ctx, aoReader, req); !errors.Is(err, domain.ErrObjectsInvalid) {
			t.Errorf("%s: %v, want ErrObjectsInvalid", name, err)
		}
	}
}
