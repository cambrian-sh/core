package postgres

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0169 D3 on the durable store (migration 0090): the binding of a
// per-action approval and the mandate of a standing authorization survive a
// restart, and reservations are exact under concurrency and revocation.
// Mandate rows use action types "pgapt-…" (resource "action-type/pgapt-…").

func cleanMandates(t *testing.T, st *PgApprovalStore) {
	t.Helper()
	clean := func() {
		bg := context.Background()
		_, _ = st.pool.Exec(bg, `DELETE FROM standing_reservations WHERE standing_id IN
			(SELECT id FROM standing_approvals WHERE resource LIKE 'action-type/pgapt-%')`) // test-only cleanup of the test's rows
		_, _ = st.pool.Exec(bg, `DELETE FROM standing_approvals WHERE resource LIKE 'action-type/pgapt-%'`)
	}
	clean()
	t.Cleanup(clean)
}

func pgMandate(actionType string) domain.ActionMandate {
	return domain.ActionMandate{AccountableOwner: domain.UserPrincipal("olga"), ActionType: actionType,
		TargetKinds: []string{"sale_order"}, Currency: "EUR", AggregateLimit: 100, MaxPerWindow: 1000, Window: time.Hour,
		Preconditions: []string{"rule:order_open"}}
}

func pgUse(actionType, key string, cost float64) domain.MandateUse {
	return domain.MandateUse{ActionKey: key, ActionType: actionType, TargetKind: "sale_order", TargetRecord: "sale_order/1",
		Cost: cost, Currency: "EUR"}
}

func TestPg_ApprovalBindingAndMandateSurviveRestart(t *testing.T) {
	st, ctx := newApprovalStore(t)
	cleanMandates(t, st)
	now := time.Now().UTC().Truncate(time.Microsecond)
	cfg := domain.DefaultApprovalPolicyConfig()
	cfg.Rules = append(cfg.Rules, domain.ApprovalClassRule{Class: "pgapt-action", Approvers: []string{"operator"}})
	pol, err := domain.NewConfigApprovalPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	seeAll := domain.ObjectsApprovalAccess(seeAllObjects{})
	h1 := domain.NewAddressedHub(domain.AddressedHubConfig{Store: st, Policy: pol, Access: seeAll})
	b := domain.ApprovalBinding{PayloadHash: "sha256:pg", Namespace: "default", Subject: "machine/M3", TargetSystem: "erp:odoo",
		TargetKind: "equipment", TargetRecord: "equipment/42", TargetVersion: "ev_1", PolicyVersion: "risk:1", Cost: 7.25,
		Currency: "EUR", ValidUntil: now.Add(time.Hour)}
	it, err := h1.Raise(ctx, domain.ApprovalRequest{Kind: "pgapt-action", ActionClass: "pgapt-action", ToolName: "pgapt-action",
		Object: "action/pg-1", Binding: &b, Timeout: time.Hour})
	if err != nil || it.State != domain.ApprovalPending {
		t.Fatalf("raise: %+v %v", it, err)
	}
	h2 := domain.NewAddressedHub(domain.AddressedHubConfig{Store: st, Policy: pol, Access: seeAll}) // the restart
	got, err := h2.Get(ctx, it.ID)
	if err != nil || got.Binding == nil || got.Binding.MaterialKey() != b.MaterialKey() || !got.Binding.ValidUntil.Equal(b.ValidUntil) {
		t.Fatalf("binding after restart: %+v %v", got.Binding, err)
	}
	if _, err := h2.Answer(ctx, it.ID, domain.ApprovalAnswer{Approved: true, By: domain.OperatorApprover("root")}); err != nil {
		t.Fatal(err)
	}
	if _, err := h2.AuthorizeBound(ctx, it.ID, b); err != nil {
		t.Fatalf("authorize after restart: %v", err)
	}
	moved := b
	moved.TargetVersion = "ev_2"
	if _, err := h2.AuthorizeBound(ctx, it.ID, moved); !errors.Is(err, domain.ErrApprovalBindingChanged) {
		t.Fatalf("moved target version authorized: %v", err)
	}

	s, err := h1.GrantMandate(ctx, domain.MandateGrant{Scope: "pg", Mandate: pgMandate("pgapt-expedite@1")}, domain.Approver{Principal: domain.UserPrincipal("olga")})
	if err != nil {
		t.Fatal(err)
	}
	back, err := h2.Standing(ctx, s.ID)
	if err != nil || back.Mandate == nil || back.Mandate.Version != 1 || back.Mandate.Window != time.Hour || back.Mandate.Preconditions[0] != "rule:order_open" {
		t.Fatalf("mandate after restart: %+v %v", back.Mandate, err)
	}
}

// S1-style exactness on a small scale, and U3's "retries reserve once": 40
// concurrent actions of cost 3 against an aggregate of 100, each tried twice,
// reserve exactly 33 (99), never more.
func TestPg_MandateReservationIsAtomicUnderConcurrency(t *testing.T) {
	st, ctx := newApprovalStore(t)
	cleanMandates(t, st)
	h := domain.NewAddressedHub(domain.AddressedHubConfig{Store: st})
	s, err := h.GrantMandate(ctx, domain.MandateGrant{Scope: "pg", Mandate: pgMandate("pgapt-burst@1")}, domain.Approver{Principal: domain.UserPrincipal("olga")})
	if err != nil {
		t.Fatal(err)
	}
	var ok, limited atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		for try := 0; try < 2; try++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, err := h.ReserveMandate(ctx, s.ID, pgUse("pgapt-burst@1", fmt.Sprintf("act-%d", i), 3))
				switch {
				case err == nil:
					ok.Add(1)
				case errors.Is(err, domain.ErrMandateLimit):
					limited.Add(1)
				default:
					t.Errorf("reserve %d: %v", i, err)
				}
			}(i)
		}
	}
	wg.Wait()
	var n int
	var total float64
	if err := st.pool.QueryRow(ctx, `SELECT count(*), COALESCE(sum(cost),0) FROM standing_reservations WHERE standing_id = $1`, s.ID).Scan(&n, &total); err != nil {
		t.Fatal(err)
	}
	if n != 33 || total != 99 {
		t.Fatalf("reserved %d actions for %g; want 33 for 99 (no overrun, no double count)", n, total)
	}
	if ok.Load() < 33 || ok.Load()+limited.Load() != 80 {
		t.Fatalf("outcomes: %d ok, %d limited", ok.Load(), limited.Load())
	}
}

// seeAllObjects lets every approver see every object at every version.
type seeAllObjects struct{ domain.Objects }

func (seeAllObjects) GetObject(_ context.Context, _ domain.PrincipalRef, _, id string) (domain.ObjectView, error) {
	return domain.ObjectView{EntityID: id, Properties: []domain.ObjectProperty{{Source: "erp:odoo", EvidenceID: "ev_1"}}}, nil
}
