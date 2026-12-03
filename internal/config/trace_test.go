package config

import (
	"strings"
	"testing"
	"time"
)

// ENG-3500: execution.trace.agent_copy_interval_ms — how often running
// sandboxed agents' trace lines are copied — defaults to 2 s, takes the
// operator's value, and refuses a negative one.
func TestTraceConfig_AgentCopyInterval(t *testing.T) {
	if got := (TraceConfig{}).AgentCopyInterval(); got != 2*time.Second {
		t.Errorf("default = %s, want 2s", got)
	}
	if got := (TraceConfig{AgentCopyIntervalMS: 250}).AgentCopyInterval(); got != 250*time.Millisecond {
		t.Errorf("250 ms = %s", got)
	}
	errs := TraceConfig{AgentCopyIntervalMS: -1}.validate()
	if len(errs) != 1 || !strings.Contains(errs[0], "agent_copy_interval_ms") {
		t.Errorf("negative interval: %v", errs)
	}
	if errs := (TraceConfig{Enabled: true, Dir: "x"}).validate(); len(errs) != 0 {
		t.Errorf("valid block refused: %v", errs)
	}
}
