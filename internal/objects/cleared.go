package objects

// ClearAdmissible renders the write condition of a cleared row (ADR-0161 D5,
// typed absence): TRUE when the same evidence source's latest current row of
// (namespace, entity, predicate) — not retired now, best by (event time, id),
// the order Current uses within a source — is a value. So a clear is written
// only when the property had a value from that source: an always-empty field
// leaves no rows, and a second empty delivery after a clear writes nothing.
// The typed-row writers put it in the insert's own WHERE, after the entity
// lock (LockedInsertCTE), so the decision and the write are one statement.
//
// ns, entity and predicate are SQL expressions of the row being written;
// evidence is its evidence uuid expression (NULL: the row has no evidence,
// whose source is "", as readCandidates reads it).
func ClearAdmissible(ns, entity, predicate, evidence string) string {
	return `COALESCE((SELECT lo.value_type <> 'cleared' FROM observations lo
		LEFT JOIN evidence le ON le.id = lo.evidence_id
		WHERE lo.namespace_id = ` + ns + ` AND lo.entity_id = ` + entity + ` AND lo.predicate = ` + predicate + `
		  AND COALESCE(le.source_id, '') = COALESCE((SELECT ce.source_id FROM evidence ce WHERE ce.id = ` + evidence + `), '')` +
		NotRetired("lo") + `
		ORDER BY lo.occurred_at DESC, lo.id DESC LIMIT 1), FALSE)`
}
