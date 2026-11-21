package objects

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz/rowfence"
)

// Erased inputs of an as-of answer (ADR-0161 D12). An ADR-0137 erase deletes
// the typed rows of the erased evidence and leaves one content-free
// typed_row_erasures row per row and entity (postgres.eraseTypedRowHistory,
// migration 0076). An as-of answer is exact except where its view would have
// admitted such a row at T; those are reported, never their content.
//
// The view's test on the trace is the one its clocks allow: observed admits a
// row applied and learned by T, reconstructed one learned by T. The rows'
// retirement history went with them (it is keyed by their source_ref), so a
// row that was retired at T is still reported: the report may name an input
// the answer would not have used, never miss one it would have.
//
// Access: the trace keeps the classification the row was fenced by (its
// evidence's tags and parties, and its row classification, ADR-0158 D2); a
// reader is told about an erased input only when they could have read it.

// readErasedInputs reads the erased inputs of entityID admitted by a.View at
// a.At that scope could have read, oldest first.
func readErasedInputs(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns, entityID string, a asOfSpec) ([]domain.ObjectErasedInput, error) {
	cond := "learned_at <= $3"
	if a.View == domain.ObjectViewObserved {
		cond = "applied_at <= $3 AND learned_at <= $3"
	}
	rows, err := tx.Query(ctx, `SELECT row_kind, property, source, COALESCE(mapping_revision, 0), applied_at, learned_at,
			erased_at, tags, parties, row_tags
		FROM typed_row_erasures WHERE namespace_id = $1 AND entity_id = $2 AND `+cond+`
		ORDER BY applied_at, id`, ns, entityID, a.At.UTC())
	if err != nil {
		return nil, fmt.Errorf("objects: erased inputs: %w", err)
	}
	defer rows.Close()
	var out []domain.ObjectErasedInput
	for rows.Next() {
		var in domain.ObjectErasedInput
		var applied, learned, erased time.Time
		var tags, parties, rowTags []string
		if err := rows.Scan(&in.Kind, &in.Property, &in.Source, &in.MappingRevision, &applied, &learned, &erased,
			&tags, &parties, &rowTags); err != nil {
			return nil, fmt.Errorf("objects: erased inputs: %w", err)
		}
		if !erasedReadable(scope, tags, parties, rowTags) {
			continue
		}
		in.AppliedAt, in.LearnedAt, in.ErasedAt = applied.UTC(), learned.UTC(), erased.UTC()
		out = append(out, in)
	}
	return out, rows.Err()
}

// erasedReadable is the typed-row fence on a trace: the evidence's
// classification AND, with the row classification added, the same parties
// (ADR-0158 D2), applied through internal/authz/rowfence (AGENTS.md §2.5).
func erasedReadable(scope *domain.TagPredicate, tags, parties, rowTags []string) bool {
	if !rowfence.Readable(scope, rowfence.Classification{Tags: tags, Parties: parties}) {
		return false
	}
	if len(rowTags) == 0 {
		return true
	}
	return rowfence.Readable(scope, rowfence.Classification{Tags: append(append([]string{}, tags...), rowTags...), Parties: parties})
}
