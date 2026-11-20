package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ADR-0161 D7 against a real, migrated Postgres (PG_TEST_DSN; 0069). Rows use
// the "pgcov-" source prefix.
func newSourceCoverageStore(t *testing.T) (*PgSourceCoverageStore, context.Context) {
	t.Helper()
	dsn, _ := pgscratch.Migrated(t) // skips without PG_TEST_DSN; migrates a fresh database
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	clean := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM source_history_coverage WHERE source_id LIKE 'pgcov-%'`)
	}
	clean()
	t.Cleanup(clean)
	return NewPgSourceCoverageStore(pool), ctx
}

// Draft → list (unconfirmed) → a person confirms with a correction → a re-draft
// with the same values keeps the confirmation → a changed re-draft clears it.
func TestPg_SourceCoverageDraftConfirmRedraft(t *testing.T) {
	st, ctx := newSourceCoverageStore(t)
	connected := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	draft := []domain.SourceCoverage{
		{SourceID: "pgcov-a", Kind: "order", Property: "status", Coverage: domain.CoverageOverwritten, ConnectedAt: connected, DraftedBy: "test"},
		{SourceID: "pgcov-a", Kind: "order", Property: "promised_date", Coverage: domain.CoverageKeptLogged, ConnectedAt: connected,
			KnownGaps: "writes with tracking disabled", DraftedBy: "test"},
	}
	if err := st.DraftCoverage(ctx, draft); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListCoverage(ctx, "pgcov-a")
	if err != nil || len(rows) != 2 {
		t.Fatalf("list: %v %d rows", err, len(rows))
	}
	if rows[0].Property != "promised_date" || rows[0].KnownGaps != "writes with tracking disabled" || !rows[0].ConnectedAt.Equal(connected) {
		t.Errorf("row 0 = %+v", rows[0])
	}
	for _, r := range rows {
		if r.Confirmed() {
			t.Fatalf("%s confirmed by a draft", r.Key())
		}
	}

	// An agent cannot confirm; nothing changes.
	if _, err := st.ConfirmCoverage(ctx, domain.CoverageConfirmation{SourceID: "pgcov-a", By: domain.AgentPrincipal("drafter")}); !errors.Is(err, domain.ErrCoverageConfirmerNotPerson) {
		t.Fatalf("agent confirm: %v", err)
	}
	// A correction of an undrafted property is refused and confirms nothing.
	if _, err := st.ConfirmCoverage(ctx, domain.CoverageConfirmation{SourceID: "pgcov-a", By: domain.UserPrincipal("alice"),
		Corrections: []domain.SourceCoverage{{Kind: "order", Property: "nope", Coverage: domain.CoverageKept}}}); err == nil || !strings.Contains(err.Error(), "order.nope") {
		t.Fatalf("undrafted correction: %v", err)
	}
	if rows, _ := st.ListCoverage(ctx, "pgcov-a"); rows[0].Confirmed() || rows[1].Confirmed() {
		t.Fatal("a refused confirmation confirmed rows")
	}

	at := time.Date(2026, 6, 2, 10, 0, 0, 0, time.UTC)
	got, err := st.ConfirmCoverage(ctx, domain.CoverageConfirmation{SourceID: "pgcov-a", By: domain.UserPrincipal("alice"), At: at,
		Corrections: []domain.SourceCoverage{{Kind: "order", Property: "status", Coverage: domain.CoveragePartialFrom(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range got {
		if !r.Confirmed() || r.ConfirmedBy != domain.UserPrincipal("alice") || !r.ConfirmedAt.Equal(at) {
			t.Errorf("%s not confirmed by alice at %v: %+v", r.Key(), at, r)
		}
	}
	if got[1].Coverage != "partial_from 2026-01-01" || !got[1].ConnectedAt.Equal(connected) {
		t.Errorf("correction not applied: %+v", got[1])
	}

	// Same values again: confirmations survive.
	draft[0].Coverage = got[1].Coverage
	if err := st.DraftCoverage(ctx, draft); err != nil {
		t.Fatal(err)
	}
	rows, _ = st.ListCoverage(ctx, "pgcov-a")
	if !rows[0].Confirmed() || !rows[1].Confirmed() {
		t.Fatalf("an unchanged re-draft cleared a confirmation: %+v", rows)
	}
	// A changed value: that row only goes back to drafted.
	draft[1].Coverage = domain.CoverageOverwritten
	if err := st.DraftCoverage(ctx, draft); err != nil {
		t.Fatal(err)
	}
	rows, _ = st.ListCoverage(ctx, "pgcov-a")
	if rows[0].Confirmed() || !rows[1].Confirmed() {
		t.Fatalf("changed re-draft: promised_date confirmed=%v status confirmed=%v", rows[0].Confirmed(), rows[1].Confirmed())
	}
}

func TestPg_SourceCoverageRefusals(t *testing.T) {
	st, ctx := newSourceCoverageStore(t)
	if err := st.DraftCoverage(ctx, []domain.SourceCoverage{{SourceID: "pgcov-b", Property: "x", Coverage: "mostly", ConnectedAt: time.Now()}}); err == nil {
		t.Error("an out-of-vocabulary draft was stored")
	}
	if _, err := st.ConfirmCoverage(ctx, domain.CoverageConfirmation{SourceID: "pgcov-none", By: domain.UserPrincipal("alice")}); err == nil {
		t.Error("confirming a source with no drafted coverage succeeded")
	}
	if rows, err := st.ListCoverage(ctx, "pgcov-none"); err != nil || len(rows) != 0 {
		t.Errorf("list of an unknown source: %v %v", rows, err)
	}
}
