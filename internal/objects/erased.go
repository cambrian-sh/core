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
// retirement history went with them (it is keyed by their identity), so a
// row that was retired at T is still reported: the report may name an input
// the answer would not have used, never miss one it would have.
//
// Access: the trace keeps the classification the row was fenced by (its
// evidence's tags and parties, and its row classification, ADR-0158 D2); a
// reader is told about an erased input only when they could have read it.

// readErasedInputs reads the erased inputs of entityID admitted by a.View at
// a.At that scope could have read, oldest first (the point read).
func readErasedInputs(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns, entityID string, a asOfSpec) ([]domain.ObjectErasedInput, error) {
	out, err := readErasedInputsPairs(ctx, tx, scope, ns, []histPair{{Entity: entityID, At: a.At}}, a.View)
	if err != nil {
		return nil, err
	}
	return out[0], nil
}

// readErasedInputsPairs is readErasedInputs for many (entity, T) pairs, one
// statement per historyChunk pairs, out[i] answering pairs[i]: the batched
// read (BatchAsOf) and the as-of list use it, so their reports equal the
// point read's by construction (ENG-2438).
func readErasedInputsPairs(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns string, pairs []histPair, view string) ([][]domain.ObjectErasedInput, error) {
	obs, t0 := stmtStart(ctx) // read metrics (metrics.go, ENG-2693)
	out, err := readErasedInputsPairsSQL(ctx, tx, scope, ns, pairs, view)
	if err == nil && obs != nil {
		n := 0
		for _, o := range out {
			n += len(o)
		}
		obs.stmtDone(ctx, familyErased, t0, n)
	}
	return out, err
}

func readErasedInputsPairsSQL(ctx context.Context, tx pgx.Tx, scope *domain.TagPredicate, ns string, pairs []histPair, view string) ([][]domain.ObjectErasedInput, error) {
	// The known view reads erasures by their learned time too: a trace keeps no
	// recording time (ADR-0161 D12 traces predate revision 7), so an erased
	// history row counts from when it was learned — conservative, never early.
	cond := "e.learned_at <= p.t"
	if view == domain.ObjectViewObserved {
		cond = "e.applied_at <= p.t AND e.learned_at <= p.t"
	}
	out := make([][]domain.ObjectErasedInput, len(pairs))
	for start := 0; start < len(pairs); start += historyChunk {
		end := min(start+historyChunk, len(pairs))
		b := &sqlb{scope: scope}
		sql := b.pairsCTE(pairs[start:end]) + `
			SELECT p.ord, e.row_kind, e.property, e.source, COALESCE(e.mapping_revision, 0), e.applied_at, e.learned_at,
				e.erased_at, e.tags, e.parties, e.row_tags
			FROM p JOIN typed_row_erasures e ON e.namespace_id = ` + b.arg(ns) + ` AND e.entity_id = p.entity AND ` + cond + `
			ORDER BY p.ord, e.applied_at, e.id`
		rows, err := tx.Query(ctx, sql, b.args...)
		if err != nil {
			return nil, fmt.Errorf("objects: erased inputs: %w", err)
		}
		for rows.Next() {
			var ord int64
			var in domain.ObjectErasedInput
			var applied, learned, erased time.Time
			var tags, parties, rowTags []string
			if err := rows.Scan(&ord, &in.Kind, &in.Property, &in.Source, &in.MappingRevision, &applied, &learned, &erased,
				&tags, &parties, &rowTags); err != nil {
				rows.Close()
				return nil, fmt.Errorf("objects: erased inputs: %w", err)
			}
			if !erasedReadable(scope, tags, parties, rowTags) {
				continue
			}
			in.AppliedAt, in.LearnedAt, in.ErasedAt = applied.UTC(), learned.UTC(), erased.UTC()
			i := start + int(ord) - 1
			out[i] = append(out[i], in)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("objects: erased inputs: %w", err)
		}
	}
	return out, nil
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
