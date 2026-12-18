package exploratory

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENGINE-REQ-60: The engine shall record which sandbox form ran each run.
//
// Given a deployment configured for the container sandbox
// When run_python runs
// Then the ledger entry names the container form
//
// Real path: the run_python kernel tool and its ledger record. The sandboxed
// run reports what contained it (SandboxedRunResult.Containment, the
// sandbox's own report); the container runner's report is stood in here.
//
// Scenario: ENGINE-REQ-60 Sandbox form is recorded
// CAMBR-DF208: the run_python ledger entry does not name the sandbox form
func TestCall_TheLedgerEntryNamesTheContainerSandboxForm(t *testing.T) {
	const containment = "runner docker: container, network none, read-only root"
	run := &fakeRun{res: domain.SandboxedRunResult{Status: domain.SandboxedRunSucceeded, Stdout: "3\n",
		Duration: time.Second, Containment: containment}}
	w := &recWriter{}
	tool := newTool(t, run, w, []string{ToolName}, false)
	if _, err := tool.Call(context.Background(), domain.KernelToolCall{AgentID: "analyst", SessionTokenID: "l",
		ArgsJSON: []byte(`{"code":"print(3)"}`), Staged: stagedCall{dir: t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
	if len(w.recs) != 1 {
		t.Fatalf("run_python wrote %d ledger records, want 1", len(w.recs))
	}
	if !strings.Contains(string(w.recs[0].Body), containment) {
		t.Fatalf("the ledger entry does not name the sandbox form %q: %s", containment, w.recs[0].Body)
	}
}
