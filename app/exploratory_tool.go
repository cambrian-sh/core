package app

import (
	"context"
	"log/slog"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/exploratory"
	subnetwork "github.com/cambrian-sh/core/internal/substrate/network"
)

// wireExploratoryTool registers run_python (ADR-0164 D4/D6, ENG-2366): the
// agents' exploratory analysis code on the kernel's one sandboxed Python run,
// replacing the retired Docker code-sandbox MCP server. Offered only to an
// agent whose profile allowlist names run_python, never to a subtask worker.
// Called after wireLedger (it records through the ledger's classified writer)
// and before wireStagedInputs has to exist: the executor stages its inputs
// at call time through ToolExecutor.Stager.
func wireExploratoryTool(run domain.SandboxedPythonRun, server *subnetwork.Server, gateway any, reg domain.AgentRegistry) {
	if run == nil || server == nil || server.ToolExecutor == nil || reg == nil {
		return
	}
	lr, ok := gateway.(leaseResolver)
	if !ok {
		slog.Warn("ADR-0164 D4: run_python not offered: the LLM gateway resolves no leases")
		return
	}
	d := exploratory.Deps{
		Run: run,
		LeaseAgent: func(l domain.LeaseID) (string, bool) {
			b, ok := lr.ResolveLease(l)
			return b.AgentID, ok
		},
		IsChild: server.ToolExecutor.Subtasks().IsChild,
		Manifest: func(ctx context.Context, agentID string) (*domain.AgentManifest, error) {
			return reg.GetManifest(ctx, agentID)
		},
	}
	if server.Ledger != nil {
		d.Writer = server.Ledger.Writer
	}
	tool, err := exploratory.New(d)
	if err != nil {
		slog.Error("ADR-0164 D4: run_python not wired", "err", err)
		return
	}
	server.ToolExecutor.KernelTools = append(server.ToolExecutor.KernelTools, tool)
	slog.Info("ADR-0164 D4: run_python (exploratory code on the sandboxed Python run) offered to allowlisted agents",
		"ledger", server.Ledger != nil)
}
