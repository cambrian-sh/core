package postgres

import (
	"context"
	"fmt"

	"github.com/cambrian-sh/core/internal/objects"
)

// eraseTypedRowHistory is the ADR-0161 D12 part of the evidence cascade, run in
// the erase transaction BEFORE the typed rows are deleted:
//
//  1. every observation and event of the erased evidence leaves one
//     typed_row_erasures row per entity it described (an event: per role) —
//     content-free: entity id, property (predicate / event type), kind, source,
//     mapping revision, the clocks a history view admits a row by, the
//     classification it was fenced by, and the erasure. No value, no identity,
//     no evidence id. As-of reads report these as erased inputs.
//  2. the rows' retirement state and retirement-log entries are deleted: they
//     are keyed by the row's identity (ADR-0147 D17: its stored parts), which
//     carries the record's key.
func eraseTypedRowHistory(ctx context.Context, run *erasureRun, evidenceIDs []string) error {
	if _, err := run.tx.Exec(ctx, `
INSERT INTO typed_row_erasures (request_id, namespace_id, entity_id, row_kind, property, source,
    mapping_revision, applied_at, learned_at, tags, parties, row_tags)
SELECT $2, o.namespace_id, o.entity_id, 'observation', o.predicate, COALESCE(ev.source_id, ''),
    o.mapping_revision, o.created_at, COALESCE(o.learned_at, o.created_at),
    COALESCE(ev.classification, '{}'), COALESCE(ev.parties, '{}'), COALESCE(o.classification, '{}')
FROM observations o LEFT JOIN evidence ev ON ev.id = o.evidence_id
WHERE o.evidence_id = ANY(evidence_id_keys($1::text[]))
UNION ALL
SELECT $2, t.namespace_id, r.entity_id, 'event', t.event_type, COALESCE(ev.source_id, ''),
    t.mapping_revision, t.created_at, COALESCE(t.learned_at, t.created_at),
    COALESCE(ev.classification, '{}'), COALESCE(ev.parties, '{}'), COALESCE(t.classification, '{}')
FROM events t JOIN event_roles r ON r.event_id = t.id LEFT JOIN evidence ev ON ev.id = t.evidence_id
WHERE t.evidence_id = ANY(evidence_id_keys($1::text[]))`, evidenceIDs, run.requestID); err != nil {
		return fmt.Errorf("erase: typed-row erasure trace: %w", err)
	}
	// The rows' identities in the retirement tables' non-NULL form (ADR-0147
	// D17): the retirement state and log are keyed on them.
	ident := func(t string) string {
		return `SELECT namespace_id, base_ref, ` + objects.IdentityRevision(t) + `, ` + objects.IdentityKey(t) + `, ` +
			objects.IdentityRevisionText(t) + ` FROM ` + t + ` WHERE evidence_id = ANY(evidence_id_keys($1::text[])) AND base_ref <> ''`
	}
	refs := ident("observations") + ` UNION ` + ident("events")
	const key = `(namespace_id, base_ref, mapping_revision, source_revision_key, source_revision_text)`
	if err := run.exec(ctx, eraseRetirementLog, `DELETE FROM typed_row_retirement_log
		WHERE `+key+` IN (`+refs+`)`, evidenceIDs); err != nil {
		return err
	}
	return run.exec(ctx, eraseRetirements, `DELETE FROM typed_row_retirements
		WHERE `+key+` IN (`+refs+`)`, evidenceIDs)
}
