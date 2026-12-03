package app

import (
	"log/slog"

	"github.com/cambrian-sh/core/internal/answerability"
	subnetwork "github.com/cambrian-sh/core/internal/substrate/network"
)

// wireAnswerability serves check_data_coverage (internal/answerability;
// ENG-3461, owner decision 2026-12-03) as a kernel tool on the ToolExecutor,
// beside company_records: it grades the entities and measures an agent pulled
// out of a question against the live declarations and their approved
// annotations. Always on, with no config key: it is read-only, reads
// declarations only and blocks nothing (owner decision: placement (c), no
// flag needed). decl is the live ontology; nil serves nothing.
func wireAnswerability(server *subnetwork.Server, decl answerability.Declarations) {
	if server == nil || server.ToolExecutor == nil || decl == nil {
		return
	}
	tool, err := answerability.New(decl)
	if err != nil {
		slog.Error("ENG-3461: check_data_coverage not served", "err", err)
		return
	}
	server.ToolExecutor.KernelTools = append(server.ToolExecutor.KernelTools, tool)
	slog.Info("ENG-3461: check_data_coverage served")
}
