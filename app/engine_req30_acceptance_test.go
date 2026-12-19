package app

import (
	"context"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/internal/config"
)

// ENGINE-REQ-30: the engine shall not fall back silently to in-memory storage
// for approvals; without durable approval storage and without a development
// override it shall stop with an error that names the approval store.
//
// Given no approval tables and no development override
// When the kernel builds its approval hub
// Then it fails with an error about the approval store
//
// Scenario: ENGINE-REQ-30 No silent memory fallback
func TestAcceptance_EngineReq30_NoSilentMemoryFallback(t *testing.T) {
	// No approval tables (no pool reaches them) and no development override.
	hub, err := buildApprovalHub(context.Background(), config.DefaultConfig(), nil, nil, nil, nil, nil)
	if err == nil {
		t.Fatalf("the approval hub started without durable storage (hub=%v); want an error about the approval store", hub != nil)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "approval") {
		t.Fatalf("the error does not name the approval store: %v", err)
	}
}
