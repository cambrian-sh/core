package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
)

// As-of citations on the run ledger (ADR-0161 D10, migration 0075). An entry's
// citations are stored as written (ledger_entries.citations); the mapping
// revisions each citation's inputs were written by are stored beside it in
// ledger_cited_revisions, keyed for a repair's lookup. They are those the
// answer stated (an as-of answer's winning rows) and those of the cited
// objects' typed rows that existed when the entry was stored (a current read's
// projection states none). That is a superset of what decided the answer: a
// repair may mark an entry whose answer did not turn on the repaired rows,
// never miss one that did.

// putCitedRevisions stores the revisions of e's citations in tx (Put).
func putCitedRevisions(ctx context.Context, tx pgx.Tx, e domain.LedgerEntry) error {
	for i, c := range e.Citations {
		ns := orDefaultNamespace(c.Namespace)
		sources := make([]string, len(c.MappingRevisions))
		revs := make([]int32, len(c.MappingRevisions))
		for j, r := range c.MappingRevisions {
			sources[j], revs[j] = r.Source, int32(r.Revision)
		}
		ents := c.EntityIDs
		if ents == nil {
			ents = []string{}
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO ledger_cited_revisions (entry_id, citation, namespace_id, source, mapping_revision)
SELECT $1, $2, $3, x.source, x.rev FROM (
    SELECT s.source, s.rev FROM unnest($4::text[], $5::int[]) AS s(source, rev) WHERE s.rev > 0
    UNION
    SELECT COALESCE(ev.source_id, ''), o.mapping_revision
    FROM observations o LEFT JOIN evidence ev ON ev.id = o.evidence_id
    WHERE o.namespace_id = $3 AND o.entity_id = ANY($6::text[])
      AND o.mapping_revision > 0 AND o.created_at <= $7
    UNION
    SELECT COALESCE(ev.source_id, ''), t.mapping_revision
    FROM event_roles r JOIN events t ON t.id = r.event_id LEFT JOIN evidence ev ON ev.id = t.evidence_id
    WHERE r.entity_id = ANY($6::text[]) AND t.namespace_id = $3
      AND t.mapping_revision > 0 AND t.created_at <= $7
) x
ON CONFLICT DO NOTHING`, e.ID, i, ns, sources, revs, ents, e.CreatedAt.UTC()); err != nil {
			return fmt.Errorf("cited revisions of citation %d: %w", i, err)
		}
	}
	return nil
}

// fillCitedRevisions sets each citation's MappingRevisions from
// ledger_cited_revisions (stated and resolved), sorted.
func (s *PgLedgerStore) fillCitedRevisions(ctx context.Context, entries []domain.LedgerEntry) error {
	idx := map[string]int{}
	var ids []string
	for i, e := range entries {
		if len(e.Citations) > 0 {
			idx[e.ID] = i
			ids = append(ids, e.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.pool.Query(ctx, `SELECT entry_id, citation, source, mapping_revision
		FROM ledger_cited_revisions WHERE entry_id = ANY($1::text[])
		ORDER BY entry_id, citation, source, mapping_revision`, ids)
	if err != nil {
		return fmt.Errorf("cited revisions: %w", err)
	}
	defer rows.Close()
	for i := range entries {
		for j := range entries[i].Citations {
			entries[i].Citations[j].MappingRevisions = nil
		}
	}
	for rows.Next() {
		var id string
		var c, rev int
		var source string
		if err := rows.Scan(&id, &c, &source, &rev); err != nil {
			return fmt.Errorf("cited revisions: %w", err)
		}
		e := &entries[idx[id]]
		if c < 0 || c >= len(e.Citations) {
			continue
		}
		e.Citations[c].MappingRevisions = append(e.Citations[c].MappingRevisions,
			domain.LedgerCitedRevision{Source: source, Revision: rev})
	}
	return rows.Err()
}

// markInputsRepairedTx marks "inputs repaired" (ADR-0161 D10), in the
// retirement's own transaction, every ledger entry citing a (source, mapping
// revision) whose rows the identities k name: a superseded retirement is a
// mapping repair replacing those rows. Entries already marked keep their first
// mark. by is the retirement's retired_by ("mapping_revision:<n>"). Returns how
// many entries it marked.
func markInputsRepairedTx(ctx context.Context, tx pgx.Tx, namespace string, k identityKeys, by string) (int64, error) {
	tag, err := tx.Exec(ctx, `
WITH i AS (SELECT * FROM unnest($2::text[], $4::int[], $5::bytea[], $6::text[]) AS i(base, rev, key, txt)),
repaired AS (
    SELECT COALESCE(ev.source_id, '') AS source, o.mapping_revision AS rev
    FROM i JOIN observations o ON o.namespace_id = $1 AND `+identityMatchesKeys("o", "i")+`
    LEFT JOIN evidence ev ON ev.id = o.evidence_id
    WHERE o.mapping_revision > 0
    UNION
    SELECT COALESCE(ev.source_id, ''), t.mapping_revision
    FROM i JOIN events t ON t.namespace_id = $1 AND `+identityMatchesKeys("t", "i")+`
    LEFT JOIN evidence ev ON ev.id = t.evidence_id
    WHERE t.mapping_revision > 0)
UPDATE ledger_entries le SET inputs_repaired_at = now(), inputs_repaired_by = $3
WHERE le.inputs_repaired_at IS NULL AND le.id IN (
    SELECT c.entry_id FROM ledger_cited_revisions c JOIN repaired r
      ON c.source = r.source AND c.mapping_revision = r.rev
    WHERE c.namespace_id = $1)`, namespace, k.bases, by, k.revs, k.keys, k.texts)
	if err != nil {
		return 0, fmt.Errorf("mark ledger inputs repaired: %w", err)
	}
	return tag.RowsAffected(), nil
}
