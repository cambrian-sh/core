package domain

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// stagedKernelTool is a kernel tool that declares staged inputs (run_python's
// shape, ENG-2366): it records what the executor handed it.
type stagedKernelTool struct{ got KernelToolCall }

func (k *stagedKernelTool) Spec() SystemTool {
	return SystemTool{Name: "k_staged", StagedInputs: true, Effects: []ToolEffect{EffectRead}}
}

func (k *stagedKernelTool) Call(_ context.Context, call KernelToolCall) ([]byte, error) {
	k.got = call
	return []byte(`{"ok":true}`), nil
}

type fakeStaged struct{ cleaned *int }

func (f fakeStaged) Meta() map[string]any    { return map[string]any{StagedInputsMetaDir: "/x"} }
func (f fakeStaged) Sources() []string       { return []string{"led_src"} }
func (f fakeStaged) Outputs() []StagedOutput { return nil }
func (f fakeStaged) Cleanup()                { *f.cleaned++ }

type fakeStager struct {
	inputs  []string
	cleaned int
	fail    error
}

func (f *fakeStager) Argument() string { return DefaultStagedInputsArgument }
func (f *fakeStager) Stage(_ context.Context, in StageRequest) (StagedCall, error) {
	f.inputs = in.Inputs
	if f.fail != nil {
		return nil, f.fail
	}
	return fakeStaged{cleaned: &f.cleaned}, nil
}

func newStagedKernelExec(t *testing.T, st ToolInputStager) (*ToolExecutor, *stagedKernelTool) {
	t.Helper()
	kt := &stagedKernelTool{}
	e, err := NewToolExecutor(ToolExecutorControls{Registry: NewInMemoryToolRegistry(), Grants: NewInMemoryGrantsStore(),
		Authz: AllowAllAuthorizer{}}, ToolExecutor{KernelTools: []KernelTool{kt}})
	if err != nil {
		t.Fatal(err)
	}
	if st != nil {
		e.Stager = st
	}
	return e, kt
}

// A kernel tool that declares staged inputs gets them through the one staging
// path (resolved under the caller's access), live only for the call; a call
// without inputs runs unstaged; with no stager, or an unreadable input, the
// call is refused and the tool never runs.
func TestKernelTool_StagedInputs(t *testing.T) {
	ctx := context.Background()
	st := &fakeStager{}
	e, kt := newStagedKernelExec(t, st)
	resp := e.Execute(ctx, ToolCallRequest{AgentID: "a", ToolName: "k_staged", ArgsJSON: []byte(`{"inputs":["led_1","f.csv"]}`)})
	if resp.Denied || resp.Error != "" {
		t.Fatalf("%+v", resp)
	}
	if kt.got.Staged == nil || kt.got.Staged.Sources()[0] != "led_src" || strings.Join(st.inputs, ",") != "led_1,f.csv" {
		t.Fatalf("staged %+v inputs %v", kt.got.Staged, st.inputs)
	}
	if st.cleaned != 1 {
		t.Errorf("the staged folder was cleaned %d times, want 1 (after the call)", st.cleaned)
	}

	kt.got = KernelToolCall{}
	resp = e.Execute(ctx, ToolCallRequest{AgentID: "a", ToolName: "k_staged", ArgsJSON: []byte(`{}`)})
	if resp.Denied || kt.got.Staged != nil {
		t.Fatalf("no inputs: %+v staged %v", resp, kt.got.Staged)
	}

	st.fail = errors.New("forbidden")
	kt.got = KernelToolCall{}
	resp = e.Execute(ctx, ToolCallRequest{AgentID: "a", ToolName: "k_staged", ArgsJSON: []byte(`{"inputs":["led_x"]}`)})
	if !resp.Denied || kt.got.AgentID != "" {
		t.Fatalf("unreadable input: %+v (tool ran: %v)", resp, kt.got.AgentID != "")
	}

	e2, kt2 := newStagedKernelExec(t, nil)
	resp = e2.Execute(ctx, ToolCallRequest{AgentID: "a", ToolName: "k_staged", ArgsJSON: []byte(`{"inputs":["led_1"]}`)})
	if !resp.Denied || kt2.got.AgentID != "" {
		t.Fatalf("no stager: %+v", resp)
	}
}
