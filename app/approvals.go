package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/scheduledtask"
)

// ErrNoDurableApprovalStore stops the kernel when the approval tables are
// missing and the development override approvals.allow_in_memory_store is off
// (ADR-0142 D11, CAMBR-DF93).
var ErrNoDurableApprovalStore = errors.New("approval store: the approval tables are missing (migration 0033 not applied); apply the migrations, or set approvals.allow_in_memory_store for development only")

// buildApprovalHub assembles THE approval hub (ADR-0142 D11): the config
// policy (the `approvals` block over the shipped defaults), durable storage
// (the 0033 tables; without them an error, unless the development override
// approvals.allow_in_memory_store keeps approvals in process), and the consent window from mcp.worker_consent_timeout_ms.
//
// It is the only construction of the hub; every approval kind — dangerous
// tools, skill access, schedules, proactive plans, machine consent and choice,
// account confirmation, publish — rides the instance it returns.
//
// declared are the plugins' approval classes (Registry.DeclareApprovalClass,
// Options.ApprovalClasses): layered over the shipped rows and under the
// operator's approvals block, so core's defaults name no premium class.
//
// access is the approver fence of per-action approvals (ADR-0169 A1); nil
// makes every bound request fail closed.
func buildApprovalHub(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, declared []domain.ApprovalClassRule,
	access domain.ApprovalAccess, roles ApprovalRoleHoldersSource, people ApprovalPeopleSource) (*domain.AddressedHub, error) {
	base, err := domain.DefaultApprovalPolicyConfig().WithDeclared(declared)
	if err != nil {
		return nil, err
	}
	policy, err := domain.NewConfigApprovalPolicy(cfg.Approvals.PolicyConfigOver(base))
	if err != nil {
		return nil, fmt.Errorf("approvals: %w", err)
	}
	store := NewApprovalStore(ctx, pool)
	if store == nil {
		// ADR-0142 D11: a restart must not lose pending approvals, so a kernel
		// without the approval tables stops here (CAMBR-DF93). Only the
		// development override approvals.allow_in_memory_store keeps them in
		// process, and says so loudly.
		if !cfg.Approvals.AllowInMemoryStore {
			return nil, ErrNoDurableApprovalStore
		}
		slog.Warn("ADR-0142: approval tables missing (migration 0033 not applied) and approvals.allow_in_memory_store is set; approvals are in-process only and will not survive a restart")
		store = domain.NewMemoryApprovalStore()
	}
	// The ADR-0154 durable action record makes the recovered execution of an
	// approval raised by an earlier kernel run happen once
	// (T-20261118-a-sync-approval-orphaned-by-a-kernel-restart). Without
	// migration 0046 the hub keeps it in process (buildActionRecordStore logs
	// the missing table when the tool stack is built).
	var actions domain.ActionRecordStore
	if pool != nil {
		if pg := postgres.NewPgActionRecordStore(pool); pg.Ready(ctx) {
			actions = pg
		}
	}
	return domain.NewAddressedHub(domain.AddressedHubConfig{
		Store:          store,
		ActionRecords:  actions,
		Policy:         policy,
		Access:         access,
		RoleHolders:    approvalRoleSource(roles),
		People:         approvalPeopleSource(people),
		DefaultTimeout: cfg.Approvals.DefaultTimeout(),
		ConsentTimeout: time.Duration(cfg.MCP.WorkerConsentTimeoutMs) * time.Millisecond, // 0 ⇒ 120 s
		SweepInterval:  cfg.Approvals.SweepInterval(),
	}), nil
}

// NewApprovalStore is the durable approval store over pool (the 0033 tables,
// with 0090's binding, mandate and reservations), or nil when there is no
// pool or the tables are missing. buildApprovalHub builds the kernel's hub
// over it; a plugin's Postgres test builds a hub over the same store.
func NewApprovalStore(ctx context.Context, pool *pgxpool.Pool) domain.ApprovalStore {
	if pool == nil {
		return nil
	}
	if pg := postgres.NewPgApprovalStore(pool); pg.Ready(ctx) {
		return pg
	}
	return nil
}

// NewActionRecordStore is the ADR-0154 durable action record over pool, or nil
// when there is no pool or migration 0046 is missing. KernelServices.ActionRecords
// is built with it (premium's action executor, ADR-0169 D13); a plugin's
// Postgres test builds over the same store. Unlike buildActionRecordStore it
// logs nothing: the tool plane already reports a missing table once.
func NewActionRecordStore(ctx context.Context, pool *pgxpool.Pool) domain.ActionRecordStore {
	if pool == nil {
		return nil
	}
	if pg := postgres.NewPgActionRecordStore(pool); pg.Ready(ctx) {
		return pg
	}
	return nil
}

// NewActionTypeStore returns the declared action-type store (ADR-0169 D1,
// ENG-2609) over pool, or nil when there is no pool or migration 0091 is
// missing (logged): KernelServices.ActionTypes is then nil and the actions
// plugin refuses to build its executor.
func NewActionTypeStore(ctx context.Context, pool *pgxpool.Pool) domain.ActionTypeStore {
	if pool == nil {
		return nil
	}
	pg := postgres.NewPgActionTypeStore(pool)
	if !pg.Ready(ctx) {
		slog.Warn("ADR-0169: action_types table missing (migration 0091 not applied); no action type can be declared or read")
		return nil
	}
	return pg
}

// buildActionRecordStore returns the ADR-0154 durable action record over the
// shared pool, or nil when there is no database or migration 0046 is missing
// (logged): idempotent writes then stay in memory, as before (ADR-0154 D6).
func buildActionRecordStore(ctx context.Context, pool *pgxpool.Pool) domain.ActionRecordStore {
	if pool == nil {
		return nil
	}
	pg := postgres.NewPgActionRecordStore(pool)
	if !pg.Ready(ctx) {
		slog.Warn("ADR-0154: action_records table missing (migration 0046 not applied); side-effecting call records stay in memory and do not survive a restart")
		return nil
	}
	return pg
}

// buildActionHistory builds the conversation action history behind the
// approver's duplicate notice: nil when the window is 0 (disabled), persisted in
// Postgres when the database has migration 0066 so a restart forgets no earlier
// write of a conversation (ENG-784), in memory otherwise.
func buildActionHistory(ctx context.Context, windowMinutes int, pool *pgxpool.Pool) *domain.ActionHistory {
	window := time.Duration(windowMinutes) * time.Minute
	if window <= 0 || pool == nil {
		return domain.NewActionHistory(window, nil)
	}
	pg := postgres.NewPgActionHistoryStore(pool)
	if !pg.Ready(ctx) {
		slog.Warn("ENG-784: action_history table missing (migration 0066 not applied); the duplicate notice forgets earlier writes on a restart")
		return domain.NewActionHistory(window, nil)
	}
	return domain.NewDurableActionHistory(window, nil, pg)
}

// wireApprovalRecovery registers the recoverers that carry out an approval
// approved after the kernel run that raised it ended
// (T-20261118-a-sync-approval-orphaned-by-a-kernel-restart; owner decision
// 2026-11-18, option A): dangerous tool calls through the executor (every
// check runs again) and schedule proposals through the schedule gate (nil when
// schedules are off: such an approve is then refused). directory confirms the
// person is still a known, active principal, as a scheduled firing does.
func wireApprovalRecovery(hub *domain.AddressedHub, exec *domain.ToolExecutor, schedules *scheduledtask.Service,
	directory func() domain.PrincipalDirectory) {
	if hub == nil {
		return
	}
	if exec != nil {
		hub.RecoverWith(domain.ApprovalIntentTool, exec.ApprovalRecoverer(directory))
	}
	if schedules != nil {
		hub.RecoverWith(domain.ApprovalIntentSchedule, schedules.ApprovalRecoverer(directory))
	}
}
