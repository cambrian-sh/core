package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// Declared action types (ADR-0169 D1, ENG-2609) against a real, migrated
// Postgres (PG_TEST_DSN; 0091). The table is append-only, so each run
// declares into namespaces of its own instead of cleaning up.
func newActionTypeStore(t *testing.T) (*PgActionTypeStore, *pgxpool.Pool, context.Context, string) {
	t.Helper()
	dsn, _ := pgscratch.Migrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	st := NewPgActionTypeStore(pool)
	if !st.Ready(ctx) {
		t.Fatal("action_types missing after migrating to HEAD")
	}
	return st, pool, ctx, fmt.Sprintf("pgat-%d", time.Now().UnixNano())
}

func pgActionType(version int) domain.ActionType {
	return domain.ActionType{
		ID: "expedite_order", Version: version,
		IntendedOutcome: "the order ships by its promised date",
		Operations: []domain.ActionOperation{{Name: "sale.order.write",
			ParameterSchema: json.RawMessage(`{"type": "object", "properties": {"commitment_date": {"type": "string"}}}`)}},
		AffectedKinds:         []string{"order"},
		CostModel:             domain.ActionCostModel{Basis: "fixed", Amount: 40, Currency: "EUR"},
		RequiredPermissions:   []string{"sales.order.edit"},
		ExpectedTransitions:   []domain.ActionTransition{{Kind: "order", Property: "commitment_date", To: "requested"}},
		Cancellation:          "before dispatch: withdraw",
		RiskClass:             "moderate",
		HazardClass:           "none",
		ConfirmationPredicate: "order.commitment_date_matches",
		ConfirmationDeadline:  2 * time.Hour,
		ApprovalExpiry:        72 * time.Hour,
		EscalationWaits:       domain.ActionEscalationWaits{Approver: 24 * time.Hour, Supervisor: 24 * time.Hour},
		Compensation:          "restore_commitment_date",
		Preconditions:         []string{"order.not_shipped"},
	}
}

func TestPg_ActionTypes_VersionedImmutableAndValidated(t *testing.T) {
	st, pool, ctx, ns := newActionTypeStore(t)
	v1 := pgActionType(1)
	d, created, err := st.DeclareActionType(ctx, ns, v1, "user:ayse", domain.PackRef{})
	if err != nil || !created || d.Author != "user:ayse" || !d.Pack.IsZero() || d.DeclaredAt.IsZero() {
		t.Fatalf("declare v1 = %+v created=%v err=%v", d, created, err)
	}
	// The same body again: a no-op that keeps the first author.
	if d, created, err := st.DeclareActionType(ctx, ns, v1, "user:other", domain.PackRef{}); err != nil || created || d.Author != "user:ayse" {
		t.Fatalf("re-declare the same body = %+v created=%v err=%v", d, created, err)
	}
	// A different body under the declared version is refused.
	changed := pgActionType(1)
	changed.RiskClass = "high"
	if _, _, err := st.DeclareActionType(ctx, ns, changed, "user:ayse", domain.PackRef{}); !errors.Is(err, domain.ErrActionTypeVersionChanged) {
		t.Fatalf("changed body under v1: %v, want ErrActionTypeVersionChanged", err)
	}
	// ...and declared as a new version it is accepted.
	changed.Version = 2
	if _, created, err := st.DeclareActionType(ctx, ns, changed, "user:ayse", domain.PackRef{}); err != nil || !created {
		t.Fatalf("v2: created=%v err=%v", created, err)
	}
	// Validate runs before anything is written.
	invalid := pgActionType(3)
	invalid.ConfirmationPredicate = ""
	if _, _, err := st.DeclareActionType(ctx, ns, invalid, "user:ayse", domain.PackRef{}); !errors.Is(err, domain.ErrActionTypeNoConfirmation) {
		t.Fatalf("no confirmation predicate: %v", err)
	}
	if _, err := st.LoadActionType(ctx, ns, "expedite_order@3"); !errors.Is(err, domain.ErrActionTypeNotDeclared) {
		t.Fatalf("an invalid declaration was stored: %v", err)
	}

	// Load by key: the body as declared, each version on its own.
	got, err := st.LoadActionType(ctx, ns, "expedite_order@1")
	if err != nil || got.RiskClass != "moderate" || got.ConfirmationDeadline != 2*time.Hour || len(got.Preconditions) != 1 {
		t.Fatalf("load v1 = %+v %v", got, err)
	}
	// What was loaded declares again as the same body (the stored text keeps its hash).
	if _, created, err := st.DeclareActionType(ctx, ns, got, "user:ayse", domain.PackRef{}); err != nil || created {
		t.Fatalf("re-declare the loaded body: created=%v err=%v", created, err)
	}
	if got, err := st.LoadActionType(ctx, ns, "expedite_order@2"); err != nil || got.RiskClass != "high" {
		t.Fatalf("load v2 = %+v %v", got, err)
	}
	if _, err := st.LoadActionType(ctx, "pgat-elsewhere", "expedite_order@1"); !errors.Is(err, domain.ErrActionTypeNotDeclared) {
		t.Fatalf("another namespace sees the declaration: %v", err)
	}
	if _, err := st.LoadActionType(ctx, ns, "expedite_order"); !errors.Is(err, domain.ErrActionTypeInvalid) {
		t.Fatalf("a key without a version: %v", err)
	}
	list, err := st.ListActionTypes(ctx, ns)
	if err != nil || len(list) != 2 || list[0].Type.Version != 1 || list[1].Type.Version != 2 {
		t.Fatalf("list = %+v %v", list, err)
	}

	// The table refuses an update or a delete whoever runs it.
	if _, err := pool.Exec(ctx, `UPDATE action_types SET author = 'x' WHERE namespace_id = $1`, ns); err == nil {
		t.Fatal("an UPDATE of a declared version was allowed")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM action_types WHERE namespace_id = $1`, ns); err == nil {
		t.Fatal("a DELETE of a declared version was allowed")
	}
}

func TestPg_ActionTypes_PackageProvenance(t *testing.T) {
	st, _, ctx, ns := newActionTypeStore(t)
	pkg := fmt.Sprintf("mfg_q-%d", time.Now().UnixNano())
	pack := domain.PackRef{ID: pkg, Version: "1.2.0"}
	d, created, err := st.DeclareActionType(ctx, ns, pgActionType(1), "user:approver", pack)
	if err != nil || !created || d.Pack != pack {
		t.Fatalf("declare from a package = %+v created=%v err=%v", d, created, err)
	}
	if _, _, err := st.DeclareActionType(ctx, ns, pgActionType(2), "user:ayse", domain.PackRef{}); err != nil {
		t.Fatal(err)
	}
	// A package id whose '_' would match any character in LIKE matches only itself.
	other := domain.PackRef{ID: "mfgxq-" + pkg[len("mfg_q-"):], Version: "1.0.0"}
	if _, _, err := st.DeclareActionType(ctx, ns+"-b", pgActionType(1), "user:approver", other); err != nil {
		t.Fatal(err)
	}
	got, err := st.PackageActionTypes(ctx, pkg)
	if err != nil || len(got) != 1 || got[0].Pack != pack || got[0].Namespace != ns || got[0].Type.Key() != "expedite_order@1" {
		t.Fatalf("package action types = %+v %v", got, err)
	}
	list, err := st.ListActionTypes(ctx, ns)
	if err != nil || len(list) != 2 || list[0].Pack != pack || !list[1].Pack.IsZero() {
		t.Fatalf("list with provenance = %+v %v", list, err)
	}
	if _, _, err := st.DeclareActionType(ctx, ns, pgActionType(3), "user:x", domain.PackRef{ID: "Bad ID", Version: "1"}); !errors.Is(err, domain.ErrInvalidPackRef) {
		t.Fatalf("a malformed pack: %v", err)
	}
}
