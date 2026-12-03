package domain

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type recordingPublished struct {
	principal PrincipalRef
	scope     *TagPredicate
	surface   SurfaceRef
	args      string
}

func (r *recordingPublished) Invoke(ctx context.Context, args json.RawMessage) (PublishedToolResult, error) {
	r.principal = PrincipalFromContext(ctx)
	r.scope, _ = ScopeFromContext(ctx)
	r.surface = SurfaceFromContextOr(ctx, SurfaceRef{})
	r.args = string(args)
	return PublishedToolResult{Text: "two objects", Structured: map[string]int{"count": 2}}, nil
}

func agentSurface(h PublishedToolHandler, names ...string) PublishedToolSurface {
	var s PublishedToolSurface
	for _, n := range names {
		s = append(s, PublishedToolEntry{Owner: "p", Handler: h, Tool: PublishedTool{
			Name: n, Description: "d " + n, InputSchema: []byte(`{"type":"object"}`),
			Effects: []ToolEffect{EffectRead}, AgentCallable: true,
		}})
	}
	return s
}

func TestPublishedToolDispatch_KeepsOnlyAgentCallable(t *testing.T) {
	h := &recordingPublished{}
	surface := append(agentSurface(h, "list_objects"),
		PublishedToolEntry{Owner: "p", Handler: h, Tool: PublishedTool{Name: "outside_only"}})
	d, err := NewPublishedToolDispatch(AllowAllAuthorizer{}, surface)
	if err != nil {
		t.Fatal(err)
	}
	tools := d.Tools()
	if len(tools) != 1 || tools[0].Name != "list_objects" || string(tools[0].Schema) != `{"type":"object"}` ||
		len(tools[0].Effects) != 1 || tools[0].Effects[0] != EffectRead || tools[0].Description != "d list_objects" {
		t.Fatalf("agent tools = %+v", tools)
	}
	if _, err := d.Execute(context.Background(), ToolCall{ToolName: "outside_only", AgentID: "a"}); err == nil {
		t.Fatal("a tool not offered to agents must not be served")
	}
}

func TestPublishedToolDispatch_RefusesBadDeclarations(t *testing.T) {
	h := &recordingPublished{}
	if _, err := NewPublishedToolDispatch(nil, agentSurface(h, "x")); !errors.Is(err, ErrPublishedAgentTool) {
		t.Fatalf("nil authorizer: %v", err)
	}
	machine := agentSurface(h, "poll")
	machine[0].Tool.MachineOnly = true
	if _, err := NewPublishedToolDispatch(AllowAllAuthorizer{}, machine); !errors.Is(err, ErrPublishedAgentTool) {
		t.Fatalf("machine-only: %v", err)
	}
	if _, err := NewPublishedToolDispatch(AllowAllAuthorizer{}, agentSurface(h, "x", "x")); !errors.Is(err, ErrPublishedAgentTool) {
		t.Fatalf("duplicate: %v", err)
	}
	if d, err := NewPublishedToolDispatch(AllowAllAuthorizer{}, nil); err != nil || !d.Empty() {
		t.Fatalf("empty surface: %v %v", d, err)
	}
}

func TestPublishedToolDispatch_RunsAsTheCallingAgent(t *testing.T) {
	h := &recordingPublished{}
	d, err := NewPublishedToolDispatch(AllowAllAuthorizer{}, agentSurface(h, "get_object"))
	if err != nil {
		t.Fatal(err)
	}
	// A principal already on ctx (say the person a turn is for) is NOT what the
	// handler sees: the kernel-resolved caller is.
	ctx := WithPrincipal(context.Background(), UserPrincipal("someone"))
	out, err := d.Execute(ctx, ToolCall{ToolName: "get_object", AgentID: "opsbrain-b", ArgsJSON: []byte(`{"id":"o1"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if h.principal != AgentPrincipal("opsbrain-b") || h.scope == nil || h.surface.Kind != SurfaceAgent || h.args != `{"id":"o1"}` {
		t.Fatalf("handler saw principal=%v scope=%v surface=%v args=%s", h.principal, h.scope, h.surface, h.args)
	}
	if !strings.Contains(string(out), `"text":"two objects"`) || !strings.Contains(string(out), `"count":2`) {
		t.Fatalf("result = %s", out)
	}
	if _, err := d.Execute(context.Background(), ToolCall{ToolName: "get_object", System: true}); err != nil || h.principal != SystemPrincipal {
		t.Fatalf("system call: %v principal=%v", err, h.principal)
	}
	if _, err := d.Execute(context.Background(), ToolCall{ToolName: "get_object"}); err == nil {
		t.Fatal("an anonymous call must refuse")
	}
}

// ENG-2665: an object answer keeps its fields at the top level (as an outside MCP
// client reads structuredContent), so an agent-plane caller finds e.g.
// activation.approval.ID where it would there; text and receipt never overwrite
// a field the handler set.
func TestRenderPublishedResult_Shapes(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  PublishedToolResult
		want string
	}{
		{"object", PublishedToolResult{Text: "saved", ReceiptRef: "r1",
			Structured: json.RawMessage(`{"activation":{"approval":{"ID":"a1"}}}`)},
			`{"text":"saved","activation":{"approval":{"ID":"a1"}},"receipt_ref":"r1"}`},
		{"handler text kept", PublishedToolResult{Text: "outer", Structured: map[string]string{"text": "inner"}},
			`{"text":"inner"}`},
		{"array", PublishedToolResult{Text: "two", Structured: []int{1, 2}}, `{"text":"two","structured":[1,2]}`},
		{"text only", PublishedToolResult{Text: "done"}, `{"text":"done"}`},
		// ENG-3499: the handler's field order reaches the agent, not
		// alphabetical order; text first, receipt last.
		{"order kept", PublishedToolResult{Text: "refused: 2 problems", ReceiptRef: "r9",
			Structured: json.RawMessage(`{"verdict":"refused","refusals":["a","b"],"next_step":"fix","method_eligibility":[1],"method_resolutions":[2]}`)},
			`{"text":"refused: 2 problems","verdict":"refused","refusals":["a","b"],"next_step":"fix","method_eligibility":[1],"method_resolutions":[2],"receipt_ref":"r9"}`},
		{"struct order kept", PublishedToolResult{Structured: struct {
			Zeta  string `json:"zeta"`
			Alpha int    `json:"alpha"`
		}{"z", 1}}, `{"zeta":"z","alpha":1}`},
		{"null structured", PublishedToolResult{Text: "n", Structured: json.RawMessage(`null`)}, `{"text":"n","structured":null}`},
	} {
		got, err := renderPublishedResult(tc.res)
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: %s (%v), want %s", tc.name, got, err, tc.want)
		}
	}
}
