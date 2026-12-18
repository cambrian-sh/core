// Package exploratory serves run_python, the agents' exploratory analysis code
// on the kernel's one sandboxed Python run (ADR-0164 D4 and D6, ENG-2366). It
// replaces the Docker code-sandbox MCP server (tools/code_sandbox, retired in
// the same change): ADR-0157 D5.4/D6.1 as amended (A3) name the port as the
// code sandbox, so agent-written code has no other way to run.
//
// What the tool adds on top of the port is only the agent-facing shape:
//
//   - inputs keep the staged-inputs rule (owner decision 2026-11-10, option C):
//     the executor resolves every requested input under the caller's access
//     before the tool runs (domain.KernelToolCall.Staged). A file path's bytes
//     become a kernel-written input file; a ledger id goes to the run as a
//     ledger input, staged again through the enforced reader (a dataset part
//     by link, never into memory);
//   - the code runs at the third-party tier, offline, under the execution.methods
//     limits, its outputs labelled "own method — not decision-grade" (D6);
//   - every file the code writes into OUTPUTS is recorded as a ledger artifact
//     derived from the inputs, and the run's printout with the artifact list is
//     recorded as one computed entry the agent cites (ADR-0145 D1).
//
// Who may call it: an agent whose profile allowlist names run_python exactly,
// never a run_subtasks worker (read-only fan-out, ADR-0150), the same gate as
// request_python_package.
package exploratory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ToolName is the exploratory code tool's name (a profile allowlist names it).
const ToolName = "run_python"

// Grade is what every exploratory result carries (ADR-0164 D6).
const Grade = "own method — not decision-grade"

// maxCodeBytes bounds the code argument.
const maxCodeBytes = 256 << 10

// Deps are what the tool needs. Run and the three lookups are required; Writer
// nil records nothing (the run ledger is off) and says so in every result.
type Deps struct {
	Run    domain.SandboxedPythonRun
	Writer domain.LedgerWriter
	// LeaseAgent resolves a lease to the agent it was dispatched to.
	LeaseAgent func(lease domain.LeaseID) (string, bool)
	// IsChild reports a run_subtasks worker's lease.
	IsChild func(lease domain.LeaseID) bool
	// Manifest returns the agent's manifest (its tool allowlist).
	Manifest func(ctx context.Context, agentID string) (*domain.AgentManifest, error)
}

// Tool is run_python: a kernel tool, dispatched before grants and approvals
// (domain/tool_executor.go), so it gates itself.
type Tool struct{ d Deps }

var (
	_ domain.KernelTool      = (*Tool)(nil)
	_ domain.KernelToolOffer = (*Tool)(nil)
)

// New builds the tool. Every dependency but Writer is required (AGENTS.md §2.3).
func New(d Deps) (*Tool, error) {
	if d.Run == nil {
		return nil, errors.New("run_python: no sandboxed Python run")
	}
	if d.LeaseAgent == nil || d.IsChild == nil || d.Manifest == nil {
		return nil, errors.New("run_python: lease, subtask and manifest lookups are all required")
	}
	return &Tool{d: d}, nil
}

// Spec is the menu entry. StagedInputs: the executor stages `inputs` under the
// caller's access before Call. Effects: it reads what the caller may read and
// records ledger entries; it reaches nothing outside the kernel.
func (t *Tool) Spec() domain.SystemTool {
	return domain.SystemTool{
		Name: ToolName,
		Description: "Run Python analysis code in an offline sandbox (no network, no installs) with pandas, numpy, " +
			"scipy, statsmodels, lifelines, duckdb and matplotlib. Print what you need to see: the printout is the " +
			"answer. inputs are files the code reads: ledger ids (led_...) of earlier results, or paths of the " +
			"person's files as the file tools show them; the kernel reads each with your access and the code starts " +
			"in the read-only inputs folder, so open a file by its name ('Finance/bank.csv' is 'bank.csv'), or " +
			"through the dict INPUTS, which maps each input as you wrote it to its full path. Write charts and " +
			"tables to the folder named OUTPUTS (os.path.join(OUTPUTS, 'chart.png')): each is recorded and its " +
			"ledger id returned. The result has a ledger_ref to cite for the figures. Results are exploratory (own " +
			"method), never decision-grade.",
		Schema: []byte(`{"type":"object","properties":{` +
			`"code":{"type":"string","description":"the Python code to run"},` +
			`"inputs":{"type":"array","items":{"type":"string"},"description":"files the code reads: led_... ids or the person's file paths"},` +
			`"timeout":{"type":"integer","minimum":1,"description":"seconds before the run is stopped (capped by the kernel's limit)"},` +
			`"label":{"type":"string","description":"a short name for the run"}},` +
			`"required":["code"],"additionalProperties":false}`),
		Effects:      []domain.ToolEffect{domain.EffectRead},
		StagedInputs: true,
	}
}

// OfferedTo lists the tool only for an eligible caller's lease.
func (t *Tool) OfferedTo(ctx context.Context, lease domain.LeaseID) bool {
	agentID, ok := t.d.LeaseAgent(lease)
	if !ok || agentID == "" {
		return false
	}
	return t.eligible(ctx, agentID, lease) == nil
}

// eligible is the one gate OfferedTo and Call share.
func (t *Tool) eligible(ctx context.Context, agentID string, lease domain.LeaseID) error {
	if lease != "" && t.d.IsChild(lease) {
		return errors.New("run_python is not available to a subtask worker (read-only fan-out, ADR-0150)")
	}
	m, err := t.d.Manifest(ctx, agentID)
	if err != nil || m == nil {
		return fmt.Errorf("run_python: agent %q has no manifest", agentID)
	}
	for _, p := range m.ToolAllowlist {
		if p == ToolName {
			return nil
		}
	}
	return fmt.Errorf("run_python is not in agent %q's tool allowlist; its profile must name it", agentID)
}

type args struct {
	Code    string   `json:"code"`
	Inputs  []string `json:"inputs,omitempty"`
	Timeout int      `json:"timeout,omitempty"`
	Label   string   `json:"label,omitempty"`
}

// Call runs the code. A run that started and failed is a result (status
// failed, its stderr), so the model can fix its code; a run the kernel refused
// to start is an error.
func (t *Tool) Call(ctx context.Context, call domain.KernelToolCall) ([]byte, error) {
	if call.AgentID == "" {
		return nil, errors.New("run_python: no authenticated caller")
	}
	if err := t.eligible(ctx, call.AgentID, call.SessionTokenID); err != nil {
		return nil, err
	}
	var a args
	dec := json.NewDecoder(strings.NewReader(orEmpty(call.ArgsJSON)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return nil, fmt.Errorf("run_python: arguments: %v", err)
	}
	if strings.TrimSpace(a.Code) == "" {
		return nil, errors.New("run_python: code is empty")
	}
	if len(a.Code) > maxCodeBytes {
		return nil, fmt.Errorf("run_python: code is over %d bytes", maxCodeBytes)
	}
	if a.Timeout < 0 {
		return nil, errors.New("run_python: timeout must be positive")
	}
	req, refs, err := buildRequest(a, call.Staged)
	if err != nil {
		return nil, fmt.Errorf("run_python: inputs: %v", err)
	}
	res, runErr := t.d.Run.Run(ctx, req)
	if res.Status == domain.SandboxedRunRefused || (runErr != nil && res.Status == "") {
		return nil, fmt.Errorf("run_python: not run: %v", runErr)
	}
	return t.finish(ctx, call, req, refs, res)
}

// buildRequest is the port request: the staged path inputs as kernel-written
// files, the ledger-id inputs as ledger inputs, and a one-line prelude that
// sets INPUTS and OUTPUTS and starts the code in the inputs folder.
func buildRequest(a args, staged domain.StagedCall) (domain.SandboxedRunRequest, []string, error) {
	label := strings.TrimSpace(a.Label)
	if label == "" {
		label = "exploratory analysis"
	}
	req := domain.SandboxedRunRequest{
		Kind: domain.SandboxedRunExploratory, Label: label, CollectOutputs: true,
		Limits: domain.SandboxedRunLimits{WallClock: time.Duration(a.Timeout) * time.Second},
	}
	// requested input (as the model wrote it) → its key in the run's inputs.json
	keys := map[string]string{}
	if staged != nil {
		meta := staged.Meta()
		dir, _ := meta[domain.StagedInputsMetaDir].(string)
		files, _ := meta[domain.StagedInputsMetaFiles].(map[string]any)
		requested := make([]string, 0, len(files))
		for k := range files {
			requested = append(requested, k)
		}
		sort.Strings(requested)
		for _, in := range requested {
			name, _ := files[in].(string)
			if domain.IsLedgerID(in) {
				req.LedgerInputs = append(req.LedgerInputs, in)
				keys[in] = in
				continue
			}
			if name == "" || dir == "" || path.Base(name) != name {
				return req, nil, fmt.Errorf("input %q was not staged as a plain file", in)
			}
			body, err := os.ReadFile(filepath.Join(filepath.FromSlash(dir), name))
			if err != nil {
				return req, nil, fmt.Errorf("input %q: %v", in, err)
			}
			req.Files = append(req.Files, domain.SandboxedRunFile{Name: name, Data: body})
			keys[in] = name
		}
		req.DerivedFrom = staged.Sources()
	}
	keyJSON, err := json.Marshal(keys)
	if err != nil {
		return req, nil, err
	}
	codeJSON, err := json.Marshal(a.Code)
	if err != nil {
		return req, nil, err
	}
	// The user code is compiled as its own unit, so its line numbers in a
	// traceback are its own.
	req.Script = "import json as _j, os as _o\n" +
		"_o.environ.setdefault('MPLBACKEND', 'Agg')\n" +
		"OUTPUTS = _o.path.abspath(_o.environ['CAMBRIAN_OUTPUTS'])\n" +
		"with open(_o.path.join(_o.environ['CAMBRIAN_RUN_DIR'], 'inputs.json'), encoding='utf-8') as _f:\n" +
		"    _m = _j.load(_f)\n" +
		"INPUTS = {k: _o.path.join(_o.environ['CAMBRIAN_INPUTS'], _m.get(v, v)) for k, v in " + string(keyJSON) + ".items()}\n" +
		"_o.chdir(_o.environ['CAMBRIAN_INPUTS'])\n" +
		"del _j, _o, _f, _m\n" +
		"exec(compile(" + string(codeJSON) + ", 'analysis.py', 'exec'))\n"
	refs := append(append([]string(nil), req.LedgerInputs...), req.DerivedFrom...)
	return req, dedupe(refs), nil
}

// result is the tool's answer.
type result struct {
	Status          string     `json:"status"`
	Cause           string     `json:"cause,omitempty"`
	Stdout          string     `json:"stdout"`
	Stderr          string     `json:"stderr,omitempty"`
	Outputs         []artifact `json:"outputs,omitempty"`
	NetworkAttempts []string   `json:"network_attempts,omitempty"`
	Grade           string     `json:"grade"`
	DurationMS      int64      `json:"duration_ms"`
	QueueWaitMS     int64      `json:"queue_wait_ms"`
	LedgerRef       string     `json:"ledger_ref,omitempty"`
	Note            string     `json:"note,omitempty"`
}

type artifact struct {
	Name     string `json:"name"`
	LedgerID string `json:"ledger_id"`
	Bytes    int64  `json:"bytes"`
}

// finish records a succeeded run as one computed entry and returns the answer.
func (t *Tool) finish(ctx context.Context, call domain.KernelToolCall, req domain.SandboxedRunRequest, refs []string, res domain.SandboxedRunResult) ([]byte, error) {
	out := result{
		Status: string(res.Status), Cause: res.Cause, Stdout: res.Stdout, Grade: Grade,
		NetworkAttempts: res.NetworkAttempts,
		DurationMS:      res.Duration.Milliseconds(), QueueWaitMS: res.QueueWait.Milliseconds(),
	}
	if res.Status != domain.SandboxedRunSucceeded {
		out.Stderr = res.Stderr
		out.Note = "the code did not succeed; fix it and run again"
		return json.Marshal(out)
	}
	for _, a := range res.Artifacts {
		out.Outputs = append(out.Outputs, artifact{Name: a.Name, LedgerID: a.LedgerID, Bytes: a.SizeBytes})
	}
	if t.d.Writer == nil {
		out.Note = "the run ledger is off: these figures cannot be cited as evidence"
		return json.Marshal(out)
	}
	// ENGINE-REQ-60 (CAMBR-DF208): the entry names the sandbox form that ran the
	// code, in the sandbox's own words (SandboxedRunResult.Containment), so a
	// reader can tell a container run from a process-tier run.
	body, err := json.Marshal(map[string]any{
		"tool": ToolName, "label": req.Label, "grade": Grade, "input_refs": refs,
		"stdout": res.Stdout, "outputs": out.Outputs, "sandbox": res.Containment,
	})
	if err != nil {
		return nil, err
	}
	derived := append([]string(nil), refs...)
	for _, a := range res.Artifacts {
		derived = append(derived, a.LedgerID)
	}
	ent, err := t.d.Writer.Record(ctx, domain.LedgerRecord{
		Kind: domain.LedgerComputed, Provenance: domain.LedgerProvenanceFromContext(ctx),
		ToolName: ToolName, ArgsJSON: []byte(orEmpty(call.ArgsJSON)), Writer: domain.AgentPrincipal(call.AgentID),
		DerivedFrom: dedupe(derived), ContentType: "application/json", Body: body,
	})
	if err != nil {
		out.Note = "the run could not be recorded to the ledger (" + err.Error() + "); its figures cannot be cited"
	} else {
		out.LedgerRef = ent.ID
		out.Note = "cite ledger_ref as the evidence of these figures"
	}
	return json.Marshal(out)
}

func orEmpty(b []byte) string {
	if strings.TrimSpace(string(b)) == "" {
		return "{}"
	}
	return string(b)
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := in[:0:0]
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
