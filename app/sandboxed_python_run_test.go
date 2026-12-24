package app

import (
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/kernel"
	"github.com/cambrian-sh/core/internal/sandbox"
)

// methodsSandboxPolicy is the sandboxed run's policy under the name the
// ADR-0164 acceptance tests use.
func methodsSandboxPolicy(cfg *config.Config, m config.MethodsConfig) *sandbox.Policy {
	return kernel.MethodsSandboxPolicy(cfg, m)
}
