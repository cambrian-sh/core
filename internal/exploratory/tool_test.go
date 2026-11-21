package exploratory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

type fakeRun struct {
	req domain.SandboxedRunRequest
	res domain.SandboxedRunResult
	err error
}

func (f *fakeRun) Run(_ context.Context, req domain.SandboxedRunRequest) (domain.SandboxedRunResult, error) {
	f.req = req
	return f.res, f.err
}

func (f *fakeRun) Environment(context.Context) (domain.SandboxedEnvironment, error) {
	return domain.SandboxedEnvironment{}, errors.New("not used")
}

func (f *fakeRun) RunBatch(context.Context, domain.SandboxedBatchRequest) (domain.SandboxedBatchResult, error) {
	return domain.SandboxedBatchResult{}, errors.New("not used")
}

type recWriter struct{ recs []domain.LedgerRecord }

func (w *recWriter) Record(_ context.Context, r domain.LedgerRecord) (domain.LedgerEntry, error) {
	w.recs = append(w.recs, r)
	return domain.LedgerEntry{ID: fmt.Sprintf("led_c%d", len(w.recs))}, nil
}

// stagedCall is what the executor hands a staged kernel tool.
type stagedCall struct {
	dir     string
	files   map[string]any
	sources []string
}

func (s stagedCall) Meta() map[string]any {
	return map[string]any{domain.StagedInputsMetaDir: filepath.ToSlash(s.dir), domain.StagedInputsMetaFiles: s.files}
}
func (s stagedCall) Sources() []string              { return s.sources }
func (s stagedCall) Outputs() []domain.StagedOutput { return nil }
func (s stagedCall) Cleanup()                       {}

func newTool(t *testing.T, run *fakeRun, w domain.LedgerWriter, allow []string, child bool) *Tool {
	t.Helper()
	d := Deps{Run: run, LeaseAgent: func(l domain.LeaseID) (string, bool) { return "analyst", l != "" },
		IsChild: func(domain.LeaseID) bool { return child },
		Manifest: func(_ context.Context, id string) (*domain.AgentManifest, error) {
			if id != "analyst" {
				return nil, errors.New("unknown")
			}
			return &domain.AgentManifest{ToolAllowlist: allow}, nil
		}}
	if w != nil {
		d.Writer = w
	}
	tool, err := New(d)
	if err != nil {
		t.Fatal(err)
	}
	return tool
}

func TestNew_RequiresItsDependencies(t *testing.T) {
	if _, err := New(Deps{}); err == nil {
		t.Fatal("no run must refuse")
	}
	if _, err := New(Deps{Run: &fakeRun{}}); err == nil {
		t.Fatal("no lookups must refuse")
	}
}

func TestOfferedOnlyToAnAllowlistedAgentNotASubtaskWorker(t *testing.T) {
	ctx := context.Background()
	if !newTool(t, &fakeRun{}, nil, []string{"mcp:fs/*", ToolName}, false).OfferedTo(ctx, "lease1") {
		t.Error("an agent whose allowlist names run_python must be offered it")
	}
	for name, tool := range map[string]*Tool{
		"glob is not enough": newTool(t, &fakeRun{}, nil, []string{"*"}, false),
		"not named":          newTool(t, &fakeRun{}, nil, []string{"mcp:fs/*"}, false),
		"subtask worker":     newTool(t, &fakeRun{}, nil, []string{ToolName}, true),
	} {
		if tool.OfferedTo(ctx, "lease1") {
			t.Errorf("%s: offered", name)
		}
		if _, err := tool.Call(ctx, domain.KernelToolCall{AgentID: "analyst", SessionTokenID: "lease1", ArgsJSON: []byte(`{"code":"print(1)"}`)}); err == nil {
			t.Errorf("%s: a call must be refused too", name)
		}
	}
	if newTool(t, &fakeRun{}, nil, []string{ToolName}, false).OfferedTo(ctx, "") {
		t.Error("an unknown lease must not be offered the tool")
	}
}

func TestCall_BuildsAnExploratoryRequestFromStagedInputs(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bank.csv"), []byte("a,b\n1,2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := &fakeRun{res: domain.SandboxedRunResult{Status: domain.SandboxedRunSucceeded, Stdout: "TOTAL 3\n",
		Artifacts: []domain.SandboxedArtifact{{Name: "chart.png", LedgerID: "led_art", SizeBytes: 9}}, Duration: time.Second}}
	w := &recWriter{}
	tool := newTool(t, run, w, []string{ToolName}, false)
	staged := stagedCall{dir: dir, files: map[string]any{"Finance/bank.csv": "bank.csv", "led_prev": "prev.json"},
		sources: []string{"led_read", "led_prev"}}
	out, err := tool.Call(context.Background(), domain.KernelToolCall{AgentID: "analyst", SessionTokenID: "l",
		ArgsJSON: []byte(`{"code":"print(3)","inputs":["Finance/bank.csv","led_prev"],"timeout":30}`), Staged: staged})
	if err != nil {
		t.Fatal(err)
	}
	r := run.req
	if r.Kind != domain.SandboxedRunExploratory || !r.CollectOutputs || r.Module != "" || r.Limits.WallClock != 30*time.Second {
		t.Fatalf("request %+v", r)
	}
	if len(r.Files) != 1 || r.Files[0].Name != "bank.csv" || string(r.Files[0].Data) != "a,b\n1,2\n" {
		t.Fatalf("files %+v", r.Files)
	}
	if len(r.LedgerInputs) != 1 || r.LedgerInputs[0] != "led_prev" || strings.Join(r.DerivedFrom, ",") != "led_read,led_prev" {
		t.Fatalf("ledger inputs %v derived %v", r.LedgerInputs, r.DerivedFrom)
	}
	for _, want := range []string{`"Finance/bank.csv":"bank.csv"`, `"led_prev":"led_prev"`, `INPUTS = `, `OUTPUTS = `,
		`'analysis.py'`, `"print(3)"`, `MPLBACKEND`} {
		if !strings.Contains(r.Script, want) {
			t.Errorf("script lacks %s:\n%s", want, r.Script)
		}
	}
	var res result
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err)
	}
	if res.Status != "succeeded" || res.Stdout != "TOTAL 3\n" || res.Grade != Grade || res.LedgerRef != "led_c1" ||
		len(res.Outputs) != 1 || res.Outputs[0].LedgerID != "led_art" {
		t.Fatalf("result %s", out)
	}
	if len(w.recs) != 1 {
		t.Fatalf("%d records", len(w.recs))
	}
	rec := w.recs[0]
	if rec.Kind != domain.LedgerComputed || rec.Writer != domain.AgentPrincipal("analyst") ||
		strings.Join(rec.DerivedFrom, ",") != "led_prev,led_read,led_art" || !strings.Contains(string(rec.Body), Grade) {
		t.Fatalf("record %+v %s", rec, rec.Body)
	}
}

func TestCall_FailedRunIsAResult_RefusedRunIsAnError(t *testing.T) {
	ctx := context.Background()
	call := domain.KernelToolCall{AgentID: "analyst", SessionTokenID: "l", ArgsJSON: []byte(`{"code":"raise X"}`)}
	run := &fakeRun{res: domain.SandboxedRunResult{Status: domain.SandboxedRunFailed, Cause: "exit 1", Stderr: "NameError: X"},
		err: domain.ErrSandboxedRunFailed}
	w := &recWriter{}
	out, err := newTool(t, run, w, []string{ToolName}, false).Call(ctx, call)
	if err != nil || !strings.Contains(string(out), "NameError: X") || !strings.Contains(string(out), `"status":"failed"`) {
		t.Fatalf("failed run: %s %v", out, err)
	}
	if len(w.recs) != 0 {
		t.Error("a failed run must not be recorded as evidence")
	}
	run = &fakeRun{res: domain.SandboxedRunResult{Status: domain.SandboxedRunRefused, Cause: domain.SandboxedCauseQueueFull},
		err: fmt.Errorf("%w: queue_full", domain.ErrSandboxedRunRefused)}
	if _, err := newTool(t, run, nil, []string{ToolName}, false).Call(ctx, call); err == nil || !strings.Contains(err.Error(), "queue_full") {
		t.Fatalf("refused run: %v", err)
	}
}

func TestCall_RefusesBadArgumentsAndSaysWhenNothingIsRecorded(t *testing.T) {
	ctx := context.Background()
	run := &fakeRun{res: domain.SandboxedRunResult{Status: domain.SandboxedRunSucceeded, Stdout: "1"}}
	tool := newTool(t, run, nil, []string{ToolName}, false)
	for _, args := range []string{`{}`, `{"code":"  "}`, `{"code":"x","language":"r"}`, `{"code":"x","timeout":-1}`} {
		if _, err := tool.Call(ctx, domain.KernelToolCall{AgentID: "analyst", SessionTokenID: "l", ArgsJSON: []byte(args)}); err == nil {
			t.Errorf("%s: accepted", args)
		}
	}
	out, err := tool.Call(ctx, domain.KernelToolCall{AgentID: "analyst", SessionTokenID: "l", ArgsJSON: []byte(`{"code":"print(1)"}`)})
	if err != nil || !strings.Contains(string(out), "run ledger is off") {
		t.Fatalf("%s %v", out, err)
	}
	if _, err := tool.Call(ctx, domain.KernelToolCall{SessionTokenID: "l", ArgsJSON: []byte(`{"code":"x"}`)}); err == nil {
		t.Error("an anonymous call must be refused")
	}
}
