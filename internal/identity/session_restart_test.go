package identity_test

// CAMBR-DF198: a kernel restart signs out every operator with a local account.

import (
	"context"
	"testing"

	"github.com/cambrian-sh/core/internal/identity"
)

// ENGINE-REQ-39: an operator's sign-in shall survive a kernel restart until
// it expires or is revoked.
//
// Given an operator signed in to Studio
// When the kernel restarts
// Then the next Studio call succeeds without a new sign-in
//
// Scenario: ENGINE-REQ-39 Session survives restart
func TestAcceptance_SessionSurvivesKernelRestart(t *testing.T) {
	ctx := context.Background()
	reg := identity.NewMemRegistry() // the durable stores outlive the process
	before := identity.NewLocalAccounts(reg, reg)
	if _, err := before.EnsureAccount(ctx, "op", "pw", []string{"operator"}); err != nil {
		t.Fatal(err)
	}
	token, _, err := before.Login(ctx, "op", "pw")
	if err != nil {
		t.Fatal(err)
	}

	after := identity.NewLocalAccounts(reg, reg) // the restarted kernel
	if _, err := after.Resolve(ctx, token); err != nil {
		t.Fatalf("token refused after restart: %v", err)
	}

	// A revoked token stays refused across a restart.
	if err := after.Revoke(ctx, token); err != nil {
		t.Fatal(err)
	}
	again := identity.NewLocalAccounts(reg, reg)
	if _, err := again.Resolve(ctx, token); err == nil {
		t.Fatalf("a revoked token was accepted after restart")
	}
}
