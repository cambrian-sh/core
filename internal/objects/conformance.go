package objects

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
)

// readConformance attaches to each shown property the latest characteristic
// evaluation of its current value's observation (ADR-0161 D3; table
// conformance_evaluations, migration 0074). The observation is the one the
// object row's provenance names — same entity, property, evidence and event
// time — so an evaluation is shown only beside a value the caller already
// sees: it adds no row the fences above have not admitted. A non-nil asOf
// limits it to evaluations recorded by then (ADR-0161 D6: the characteristic
// versions in force at T — each evaluation names the version it used).
func readConformance(ctx context.Context, tx pgx.Tx, ns, entityID string, asOf *time.Time, view *domain.ObjectView) error {
	var props, evidence []string
	var at []time.Time
	idx := map[[3]string]*domain.ObjectProperty{}
	for _, list := range []*[]domain.ObjectProperty{&view.Properties, &view.Extras} {
		for i := range *list {
			p := &(*list)[i]
			if p.EvidenceID == "" || p.At.IsZero() {
				continue
			}
			t := time.UnixMicro(p.At.UnixMicro()).UTC() // Postgres keeps microseconds
			props, evidence, at = append(props, p.Property), append(evidence, p.EvidenceID), append(at, t)
			idx[[3]string{p.Property, p.EvidenceID, t.Format(time.RFC3339Nano)}] = p
		}
	}
	if len(props) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
SELECT DISTINCT ON (ce.property, ce.evidence_id, ce.observed_at)
       ce.property, ce.evidence_id, ce.observed_at, ce.id, ce.kind, ce.observation_ref, ce.value::text,
       ce.verdict, ce.characteristic_id, ce.characteristic_version, ce.characteristic_label,
       ce.candidates, ce.inputs, ce.supersedes, ce.evaluated_at
  FROM conformance_evaluations ce
 WHERE ce.namespace_id = $1 AND ce.entity_id = $2
   AND (ce.property, ce.evidence_id, ce.observed_at) IN
       (SELECT * FROM unnest($3::text[], $4::text[], $5::timestamptz[]))
   AND ($6::timestamptz IS NULL OR ce.evaluated_at <= $6)
 ORDER BY ce.property, ce.evidence_id, ce.observed_at, ce.seq DESC`, ns, entityID, props, evidence, at, asOf)
	if err != nil {
		return fmt.Errorf("objects: conformance: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		e := domain.ConformanceEvaluation{Namespace: ns, EntityID: entityID}
		var evid, verdict string
		var cands, inputs []byte
		if err := rows.Scan(&e.Property, &evid, &e.ObservedAt, &e.ID, &e.Kind, &e.ObservationRef, &e.Value,
			&verdict, &e.Characteristic.ID, &e.Characteristic.Version, &e.Characteristic.Label,
			&cands, &inputs, &e.Supersedes, &e.EvaluatedAt); err != nil {
			return fmt.Errorf("objects: conformance: scan: %w", err)
		}
		e.EvidenceID, e.Verdict = domain.EvidenceID(evid), domain.ConformanceVerdict(verdict)
		e.ObservedAt, e.EvaluatedAt = e.ObservedAt.UTC(), e.EvaluatedAt.UTC()
		if err := json.Unmarshal(cands, &e.Candidates); err != nil {
			return fmt.Errorf("objects: conformance %s: candidates: %w", e.ID, err)
		}
		if len(e.Candidates) == 0 {
			e.Candidates = nil
		}
		if err := json.Unmarshal(inputs, &e.Inputs); err != nil {
			return fmt.Errorf("objects: conformance %s: inputs: %w", e.ID, err)
		}
		if len(e.Inputs) == 0 {
			e.Inputs = nil
		}
		if p := idx[[3]string{e.Property, evid, e.ObservedAt.Format(time.RFC3339Nano)}]; p != nil {
			ev := e
			p.Conformance = &ev
		}
	}
	return rows.Err()
}
