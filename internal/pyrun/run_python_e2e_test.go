package pyrun

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/exploratory"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

// run_python end to end through the real path (ENG-2366, ADR-0164 D4/D6): an
// agent's ExecuteTool reaches the kernel tool through the real ToolExecutor;
// the executor stages the person's file (read through the file-reading tool as
// the caller) with the real stager; the tool hands it to the real sandboxed
// run, which launches a real CPython in the real sandbox; the prelude gives the
// code INPUTS and OUTPUTS; the printout comes back, the file the code wrote
// becomes a ledger artifact derived from the read, and the run is recorded as
// one computed entry graded "own method". Needs a real interpreter:
//
//	CAMBRIAN_PYRUN_PYTHON_HOME=<a CPython 3.12+ installation> go test -run RunPython ./internal/pyrun/
func TestE2E_RunPythonThroughTheToolExecutor(t *testing.T) {
	home := os.Getenv("CAMBRIAN_PYRUN_PYTHON_HOME")
	if home == "" {
		t.Skip("set CAMBRIAN_PYRUN_PYTHON_HOME to a CPython 3.12+ installation")
	}
	led := &recLedger{}
	env := newE2E(t, realInterpreter(t, home), func(o *Options) { o.Ledger = led })
	ctx := context.Background()

	const reader = stagedinputs.DefaultTextReader
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: reader, Effects: []domain.ToolEffect{domain.EffectRead}})
	files := &fileServer{body: "item,amount\ntaxi,12.5\nlunch,30\n"}
	tool, err := exploratory.New(exploratory.Deps{
		Run: env.runner, Writer: led,
		LeaseAgent: func(domain.LeaseID) (string, bool) { return "analyst", true },
		IsChild:    func(domain.LeaseID) bool { return false },
		Manifest: func(context.Context, string) (*domain.AgentManifest, error) {
			return &domain.AgentManifest{ToolAllowlist: []string{exploratory.ToolName}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	te, err := domain.NewToolExecutor(domain.ToolExecutorControls{
		Registry: reg, Grants: domain.NewInMemoryGrantsStore(), Authz: domain.AllowAllAuthorizer{}, Unrestricted: true,
	}, domain.ToolExecutor{
		MCPHandler: files, InlineThreshold: 1 << 20,
		Stager:      stagedinputs.New(stagedinputs.Config{Root: t.TempDir()}, nil),
		KernelTools: []domain.KernelTool{tool},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The executor records the person's file read in its own ledger; the
	// stager names that entry as the source every output derives from.
	reads := &recLedger{}
	te.Ledger = reads
	code := `import csv, os
print(sorted(os.listdir('.')))
with open(INPUTS['Finance/expenses.csv'], encoding='utf-8') as f:
    total = sum(float(r['amount']) for r in csv.DictReader(f))
print('TOTAL', total)
with open(os.path.join(OUTPUTS, 'summary.txt'), 'w', encoding='utf-8') as f:
    f.write('total=%s\n' % total)
`
	args, _ := json.Marshal(map[string]any{"code": code, "inputs": []string{"Finance/expenses.csv"}, "label": "expenses"})
	resp := te.Execute(ctx, domain.ToolCallRequest{AgentID: "analyst", ToolName: exploratory.ToolName, ArgsJSON: args})
	if resp.Denied || resp.Error != "" {
		if strings.Contains(resp.Error, domain.SandboxedCauseUnenforced) {
			t.Skipf("this host cannot enforce the kernel-only tier: %s", resp.Error)
		}
		t.Fatalf("denied=%v reason=%q error=%q", resp.Denied, resp.DenyReason, resp.Error)
	}
	var out struct {
		Status, Stdout, Stderr, Grade string
		LedgerRef                     string `json:"ledger_ref"`
		Outputs                       []struct {
			Name     string
			LedgerID string `json:"ledger_id"`
		}
	}
	if err := json.Unmarshal(resp.ResultJSON, &out); err != nil {
		t.Fatalf("result %s: %v", resp.ResultJSON, err)
	}
	if out.Status != "succeeded" || !strings.Contains(out.Stdout, "TOTAL 42.5") || !strings.Contains(out.Stdout, "expenses.csv") {
		t.Fatalf("result %s", resp.ResultJSON)
	}
	if out.Grade != exploratory.Grade || out.LedgerRef == "" || len(out.Outputs) != 1 || out.Outputs[0].Name != "summary.txt" {
		t.Fatalf("result %s", resp.ResultJSON)
	}
	recs := led.records()
	if len(recs) != 2 {
		t.Fatalf("%d ledger records: %+v", len(recs), recs)
	}
	art, comp := recs[0], recs[1]
	if art.Kind != domain.LedgerArtifact || strings.TrimSpace(string(art.Body)) != "total=42.5" ||
		len(art.DerivedFrom) != 1 || len(reads.records()) != 1 {
		t.Errorf("artifact record %+v", art)
	}
	if comp.Kind != domain.LedgerComputed || comp.ToolName != exploratory.ToolName || !strings.Contains(string(comp.Body), "TOTAL 42.5") ||
		!contains(comp.DerivedFrom, out.Outputs[0].LedgerID) {
		t.Errorf("computed record %+v body %s", comp, comp.Body)
	}
	// ENGINE-REQ-60 (CAMBR-DF208): the entry names the sandbox form that ran it.
	var compBody struct{ Sandbox string }
	if err := json.Unmarshal(comp.Body, &compBody); err != nil || strings.TrimSpace(compBody.Sandbox) == "" {
		t.Errorf("the computed record does not name the sandbox form: %s (%v)", comp.Body, err)
	}
	if files.reads != 1 {
		t.Errorf("the file was read %d times through the reader tool, want 1", files.reads)
	}

	// Code that raises comes back as a failed result with its traceback,
	// pointing at the agent's own line.
	args, _ = json.Marshal(map[string]any{"code": "x = 1\nraise ValueError('planted')\n"})
	resp = te.Execute(ctx, domain.ToolCallRequest{AgentID: "analyst", ToolName: exploratory.ToolName, ArgsJSON: args})
	if err := json.Unmarshal(resp.ResultJSON, &out); err != nil || out.Status != "failed" ||
		!strings.Contains(out.Stderr, "ValueError: planted") || !strings.Contains(out.Stderr, `analysis.py", line 2`) {
		t.Fatalf("failed run: %s / %q (%v)", resp.ResultJSON, resp.Error, err)
	}
	assertNoRunFolders(t, env)
}

// fileServer plays the person's file-reading MCP tool.
type fileServer struct {
	body  string
	reads int
}

func (f *fileServer) Execute(_ context.Context, call domain.ToolCall) ([]byte, error) {
	if call.ToolName != stagedinputs.DefaultTextReader {
		return nil, fmt.Errorf("unexpected tool %s", call.ToolName)
	}
	f.reads++
	return json.Marshal([]map[string]string{{"type": "text", "text": f.body}})
}

func contains(xs []string, x string) bool {
	for _, s := range xs {
		if s == x {
			return true
		}
	}
	return false
}
