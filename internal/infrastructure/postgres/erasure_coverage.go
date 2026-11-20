package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/cambrian-sh/core/domain"
)

// Source history coverage of an erased person (ENG-2404, ADR-0161 D12: the
// coverage store joins the ADR-0137 cascade). A source_history_coverage row
// (0069) is content-free metadata about a source — which property, how much of
// its past the source keeps, from when, which writes it misses — and is not
// derived from any evidence or document, so erasing a record leaves it true.
// Its one personal datum is the PERSON who confirmed the value
// (confirmed_by / confirmed_by_kind 'user').
//
// The subject-wide memory_notes_owner selector — the operator's compliance
// erase of everything personal of one principal (ENG-2147, ENG-2254) — now also
// reaches it, in the same erase transaction: confirmed_by of every row that
// person confirmed becomes domain.CoverageConfirmerErased. The confirmation and
// its time are KEPT. Rejected: blanking confirmed_by (it would silently
// un-confirm every value the person confirmed — Arm would refuse again and the
// fact that a person confirmed would be lost) and deleting the rows (source
// metadata that is not the person's).
//
// A content-free count lands in the receipt under eraseCoverageConfirmers. No
// tombstone: a later confirmation is a new person's act, nothing to resurrect.
const eraseCoverageConfirmers = "coverage_confirmers"

// coverageConfirmerClause selects the coverage rows principal $1 confirmed.
// Shared by resolve and erase so they never disagree.
const coverageConfirmerClause = `confirmed_by = $1 AND confirmed_by_kind = 'user'`

// coverageConfirmerHeld reports whether owner still confirms any coverage row —
// a reason, besides notes text and tool arguments, for a memory_notes_owner
// candidate.
func coverageConfirmerHeld(ctx context.Context, q pgxQuerier, owner string) (bool, error) {
	has, err := tableExists(ctx, q, "source_history_coverage")
	if err != nil || !has {
		return false, err
	}
	var ok bool
	err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM source_history_coverage WHERE `+coverageConfirmerClause+`)`, owner).Scan(&ok)
	return ok, err
}

// eraseCoverageConfirmerOf replaces, inside run.tx, each named principal's id on
// the coverage rows they confirmed. matched reports whether any row changed.
func (s *PgErasureStore) eraseCoverageConfirmerOf(ctx context.Context, run *erasureRun, owners []string) (bool, error) {
	if len(owners) == 0 {
		return false, nil
	}
	has, err := tableExists(ctx, run.tx, "source_history_coverage")
	if err != nil {
		return false, fmt.Errorf("erase coverage confirmers: %w", err)
	}
	if !has {
		return false, nil
	}
	before := run.counts[eraseCoverageConfirmers]
	for _, owner := range domain.SortedUniqueIDs(owners) {
		if strings.TrimSpace(owner) == "" || owner == domain.CoverageConfirmerErased {
			continue
		}
		if err := run.exec(ctx, eraseCoverageConfirmers,
			`UPDATE source_history_coverage SET confirmed_by = $2 WHERE `+coverageConfirmerClause,
			owner, domain.CoverageConfirmerErased); err != nil {
			return false, err
		}
	}
	return run.counts[eraseCoverageConfirmers] > before, nil
}
