package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/metabolism"
	"github.com/cambrian-sh/core/internal/pyenv"
	"github.com/cambrian-sh/core/internal/pypackages"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ENGINE-REQ-59: Sandboxed code shall install only packages that an operator
// approved for that agent.
//
// Given the agent has no approval for package "requests"
// When it asks for the package
// Then nothing is installed and an approval request waits for the operator
//
// The PRD's scenario has the sandboxed import raise the approval; the owner
// chose the accepted ADR-0157 D7.9 path instead (CAMBR-QN5): the agent asks
// with request_python_package. The PRD text follows in an owner edit.
//
// Real path: the request_python_package kernel tool wired by the app
// (wirePythonPackageTool) behind the tool executor, the package service over
// the 0057 tables and THE approval hub over the 0033 tables on a migrated
// Postgres. Only the pinned uv is stood in (localPkgEnv).
//
// Scenario: ENGINE-REQ-59 Unapproved package is refused
func TestPg_AnUnapprovedPackageWaitsForTheOperatorsApproval(t *testing.T) {
	dsn, _ := pgscratch.Migrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	const agent = "req59-analyst"
	clean := func() {
		_, _ = pool.Exec(ctx, `DELETE FROM python_package_events WHERE target = $1`, agent)
		_, _ = pool.Exec(ctx, `DELETE FROM python_package_approvals WHERE target = $1`, agent)
		_, _ = pool.Exec(ctx, `DELETE FROM approvals WHERE agent_id = $1`, agent)
	}
	clean()
	t.Cleanup(clean)

	cfg := config.DefaultConfig()
	cfg.Execution.Agents.Python.RequestWaitSeconds = 1
	reg := metabolism.NewInMemoryRegistry()
	reg.SetAgent(domain.AgentDefinition{ID: agent, Name: agent, Runtime: domain.RuntimePython})
	reg.SetManifest(agent, &domain.AgentManifest{ToolAllowlist: []string{pypackages.ToolName}})
	env := &localPkgEnv{root: t.TempDir(), locks: map[string]domain.PythonPackageLock{
		"requests==2.32.3": {Entries: []domain.PythonLockEntry{{Name: "requests", Version: "2.32.3", Hashes: []string{strings.Repeat("e", 64)}}}},
	}}
	base := pyenv.Interpreter{Path: "/env/base/gen7/bin/python3", Home: "/env/base/gen7"}
	hub, err := buildApprovalHub(ctx, cfg, pool, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := pypackages.New(postgres.NewPgPythonPackageStore(pool), hub, env, pypackages.Config{
		ApprovalTTL: cfg.Execution.Agents.Python.ApprovalTTL(),
		Base:        func() (pyenv.Interpreter, error) { return base, nil },
		Declared:    func(context.Context, string) []domain.PythonPackage { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Stop)
	te := newTestToolExecutor(t, domain.ToolExecutorControls{}, domain.ToolExecutor{})
	wirePythonPackageTool(cfg.Execution.Agents.Python, svc, te, leaseTable{"lease-req59": agent}, reg)

	out := te.Execute(ctx, domain.ToolCallRequest{AgentID: agent, ToolName: pypackages.ToolName, SessionTokenID: "lease-req59",
		ArgsJSON: []byte(`{"name":"requests","version":"2.32.3","rationale":"call the supplier's API"}`)})
	var r pypackages.RequestResult
	if out.Error != "" || out.Denied || json.Unmarshal(out.ResultJSON, &r) != nil {
		t.Fatalf("request_python_package: %+v", out)
	}
	if r.Status != pypackages.RequestPending || r.ApprovalID == "" {
		t.Fatalf("an unanswered request must wait as pending with its approval: %+v", r)
	}
	if cur, err := svc.Current(agent, base); err == nil && strings.Contains(cur.Dir, "requests") {
		t.Fatalf("the package was installed without an approval: %+v", cur)
	}

	items, err := hub.List(ctx, domain.ApprovalQuery{States: []domain.ApprovalState{domain.ApprovalPending}})
	if err != nil {
		t.Fatal(err)
	}
	var card *domain.ApprovalItem
	for i := range items {
		if items[i].ID == r.ApprovalID {
			card = &items[i]
		}
	}
	if card == nil || card.Kind != domain.ApprovalKindPythonPackage || card.AgentID != agent ||
		!strings.Contains(card.ToolName, "requests==2.32.3") {
		t.Fatalf("no pending python_package approval for requests==2.32.3 in the operator's list: %+v", card)
	}
	if _, err := hub.Answer(ctx, card.ID, domain.ApprovalAnswer{Approved: false, By: domain.OperatorApprover("op-req59"),
		Reason: "not needed"}); err != nil {
		t.Fatalf("the operator cannot answer the package approval: %v", err)
	}
}
