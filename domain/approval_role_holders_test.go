package domain

import (
	"context"
	"errors"
	"testing"
)

type roleHoldersFunc func(ctx context.Context, role string) ([]PrincipalRef, error)

func (f roleHoldersFunc) RoleHolders(ctx context.Context, role string) ([]PrincipalRef, error) {
	return f(ctx, role)
}

// ADR-0142 D18 (owner decision 2026-11-25, ENG-2914): the role source is a
// constructor argument (AGENTS.md §2.3). With the organisation's holders, a
// role:<name> rule admits only them, not a stored role set outside it;
// role:operator / role:admin keep the stored set; StoredApprovalRoles (the
// explicit OSS default) checks the stored set; no source at all admits nobody.
func TestAddressedHub_RoleRuleUsesRoleHolders(t *testing.T) {
	ctx := context.Background()
	cfg, err := DefaultApprovalPolicyConfig().WithDeclared([]ApprovalClassRule{
		{Class: "role_test", Approvers: []string{"role:finance"}},
		{Class: "op_test", Approvers: []string{"role:operator"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewConfigApprovalPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var lookupErr error
	var orgReady bool
	org := roleHoldersFunc(func(_ context.Context, role string) ([]PrincipalRef, error) {
		if role != "finance" {
			t.Errorf("asked holders of %q", role)
		}
		return []PrincipalRef{UserPrincipal("fin-lead")}, lookupErr
	})
	// The composition root's indirection: the directory is built after the hub.
	h := NewAddressedHub(AddressedHubConfig{Policy: p, RoleHolders: ApprovalRoleHoldersFunc(func() ApprovalRoleHolders {
		if !orgReady {
			return nil
		}
		return org
	})})
	oss := NewAddressedHub(AddressedHubConfig{Policy: p, RoleHolders: StoredApprovalRoles{}})
	none := NewAddressedHub(AddressedHubConfig{Policy: p})
	holder, manual := UserPrincipal("fin-lead"), UserPrincipal("cli-granted")
	raise := func(class string) ApprovalItem {
		t.Helper()
		it, err := h.Raise(ctx, ApprovalRequest{Kind: class, ActionClass: class, Object: class + "/1", Beneficiary: UserPrincipal("asker")})
		if err != nil || it.State != ApprovalPending {
			t.Fatalf("raise %s: %+v %v", class, it, err)
		}
		return it
	}
	it := raise("role_test")
	// OSS, explicitly: the stored role set answers.
	if ok, _ := oss.answerable(ctx, it, Approver{Principal: manual, Roles: []string{"finance"}}); !ok {
		t.Fatal("StoredApprovalRoles: a stored role answers")
	}
	// No role source at all: nobody (fail closed).
	if ok, _ := none.answerable(ctx, it, Approver{Principal: manual, Roles: []string{"finance"}}); ok {
		t.Fatal("a hub with no role source must admit nobody to a role rule")
	}
	// The directory not built yet: nobody, not the stored set.
	if ok, _ := h.answerable(ctx, it, Approver{Principal: holder, Roles: []string{"finance"}}); ok {
		t.Fatal("before the directory is ready, a role rule admits nobody")
	}
	orgReady = true
	if ok, _ := h.answerable(ctx, it, Approver{Principal: manual, Roles: []string{"finance"}}); ok {
		t.Fatal("a role set outside the directory must not answer a role rule")
	}
	if ok, _ := h.answerable(ctx, it, Approver{Principal: holder}); !ok {
		t.Fatal("the directory's holder must answer, whatever its stored roles")
	}
	lookupErr = errors.New("directory down")
	if ok, _ := h.answerable(ctx, it, Approver{Principal: holder}); ok {
		t.Fatal("a lookup error answers no (fail closed)")
	}
	lookupErr = nil
	// role:operator keeps the stored set: the break-glass local operator.
	op := raise("op_test")
	if ok, _ := h.answerable(ctx, op, Approver{Principal: UserPrincipal("local-admin"), Roles: []string{ApprovalRoleOperator}}); !ok {
		t.Fatal("role:operator must keep the stored role set")
	}
	// End to end: the holder's answer resolves the item; the manual one is refused.
	if _, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: manual, Roles: []string{"finance"}}}); err == nil {
		t.Fatal("Answer by a non-holder must be refused")
	}
	got, err := h.Answer(ctx, it.ID, ApprovalAnswer{Approved: true, By: Approver{Principal: holder}})
	if err != nil || got.State != ApprovalApproved {
		t.Fatalf("holder's answer: %+v %v", got, err)
	}
}
