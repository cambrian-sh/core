package kernel

import (
	"testing"

	"github.com/cambrian-sh/core/internal/config"
)

func TestTraceEnv(t *testing.T) {
	if got := traceEnv(config.TraceConfig{}); got != nil {
		t.Errorf("off: %v", got)
	}
	got := traceEnv(config.TraceConfig{Enabled: true, Dir: "/tmp/tr"})
	if len(got) != 2 || got[0] != "CAMBRIAN_TRACE_DIR=/tmp/tr" || got[1] != "CAMBRIAN_TRACE_MAX_CHARS=20000" {
		t.Errorf("on: %v", got)
	}
}

// T-20261109-per-step-deadline-step-timeout-floor-ms-180-s: the composed runtime's
// tool budget is config, not the SDK's fixed 12.
func TestWorkersEnv(t *testing.T) {
	if got := workersEnv(config.WorkersConfig{}); got != nil {
		t.Errorf("zero config sets nothing: %v", got)
	}
	got := workersEnv(config.WorkersConfig{EvidenceReprompt: true, MaxToolRounds: 500})
	if len(got) != 2 || got[0] != "CAMBRIAN_EVIDENCE_REPROMPT=1" || got[1] != "CAMBRIAN_COMPOSED_MAX_TOOL_ROUNDS=500" {
		t.Errorf("on: %v", got)
	}
}

// ENG-3497: the run trace reaches the agent sandbox the composition root
// builds. On, sandboxed agents are pointed at their scratch trace/ folder (the
// kernel collects it at exit); off, the variable is not set by the sandbox.
func TestAgentSandboxFromConfig_CarriesTheTraceDir(t *testing.T) {
	if got := agentTraceDir(config.TraceConfig{Dir: "/tmp/tr"}); got != "" {
		t.Errorf("trace off: %q", got)
	}
	if got := agentTraceDir(config.TraceConfig{Enabled: true, Dir: "/tmp/tr"}); got != "/tmp/tr" {
		t.Errorf("trace on: %q", got)
	}
	for _, on := range []bool{true, false} {
		cfg := config.DefaultConfig()
		cfg.Execution.Agents.Sandbox.Enabled = true
		cfg.Execution.Agents.Sandbox.WorkRoot = t.TempDir()
		cfg.MCP.Sandbox.WorkRoot = t.TempDir()
		cfg.Execution.Trace.Enabled = on
		cfg.Execution.Trace.Dir = t.TempDir()
		sb := agentSandboxFromConfig(cfg)
		if sb == nil {
			t.Fatal("sandbox enabled but not built")
		}
		sb.ReleaseWorkRoot()
		got, set := sb.Policy().WorkdirEnv["CAMBRIAN_TRACE_DIR"]
		if set != on || (on && got != "trace") {
			t.Errorf("trace enabled=%v: sandbox CAMBRIAN_TRACE_DIR = %q (set %v)", on, got, set)
		}
	}
}
