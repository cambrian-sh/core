package app

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/cambrian-sh/core/internal/config"
)

// CAMBR-DF93: without the approval tables the hub is refused with
// ErrNoDurableApprovalStore; the development override builds an in-process hub.
func TestBuildApprovalHub_DurableStoreRequiredUnlessOverridden(t *testing.T) {
	ctx := context.Background()
	if _, err := buildApprovalHub(ctx, config.DefaultConfig(), nil, nil, nil, nil, nil); !errors.Is(err, ErrNoDurableApprovalStore) {
		t.Fatalf("no tables, no override: got %v, want ErrNoDurableApprovalStore", err)
	}
	cfg := config.DefaultConfig()
	if err := json.Unmarshal([]byte(`{"allow_in_memory_store": true}`), &cfg.Approvals); err != nil {
		t.Fatal(err)
	}
	hub, err := buildApprovalHub(ctx, cfg, nil, nil, nil, nil, nil)
	if err != nil || hub == nil {
		t.Fatalf("override set: hub=%v err=%v", hub != nil, err)
	}
}
