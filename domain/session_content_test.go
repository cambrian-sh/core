package domain

import (
	"context"
	"slices"
	"testing"
	"time"
)

// ENG-2651: the tracker records, per session, the connected source of what the
// kernel handed it; SessionContentReader reads it back for the session on ctx.

func TestProvenanceTracker_RecordsNamedAndUnnamedSourcesPerClass(t *testing.T) {
	now := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	tr := NewProvenanceTracker(time.Hour, func() time.Time { return now })
	s := NewTaintScope("L", LeaseBinding{SessionID: "S"}, "", "")
	tr.Record(s, Consumption{Class: SourceIngested, Sources: []string{"ingress:odoo-sale-order", " ingress:odoo-sale-order"}})
	tr.Record(s, Consumption{Class: SourceIngested, Sources: []string{"gmail:inbox"}})
	tr.Record(s, Consumption{Class: SourceTool, Sources: []string{"mcp:files/read"}})
	tr.Mark(s, SourceOtherAgent, nil) // the old API: a class with no name is unnamed
	st := tr.State(s)
	want := []ConsumedSource{{SourceTool, "mcp:files/read"}, {SourceIngested, "gmail:inbox"}, {SourceIngested, "ingress:odoo-sale-order"}}
	if !slices.Equal(st.Named, want) {
		t.Fatalf("named = %+v, want %+v", st.Named, want)
	}
	if !slices.Equal(st.Unnamed, []SourceClass{SourceOtherAgent}) {
		t.Fatalf("unnamed = %+v", st.Unnamed)
	}
	// An empty name is no name; an empty answer (no sources, not unnamed) adds only the class.
	s2 := NewTaintScope("L2", LeaseBinding{SessionID: "S2"}, "", "")
	tr.Record(s2, Consumption{Class: SourceIngested, Sources: []string{""}})
	tr.Record(s2, Consumption{Class: SourceTool})
	st2 := tr.State(s2)
	if !slices.Equal(st2.Unnamed, []SourceClass{SourceIngested}) || len(st2.Named) != 0 ||
		!slices.Equal(st2.Sources, []SourceClass{SourceTool, SourceIngested}) {
		t.Fatalf("state = %+v", st2)
	}
	// Expiry forgets the names with the classes.
	now = now.Add(2 * time.Hour)
	if st := tr.State(s); len(st.Named) != 0 || len(st.Unnamed) != 0 {
		t.Fatalf("expired state kept %+v", st)
	}
}

func TestSessionContent_ReadsTheSessionOnCtx(t *testing.T) {
	g := newGate(t)
	s := NewTaintScope("L", LeaseBinding{SessionID: "S", RunID: "R"}, "", "")
	g.ObserveConsumption(s, Consumption{Class: SourceIngested, Sources: []string{"ingress:odoo-sale-order"}})
	g.ObserveConsumption(s, Consumption{Class: SourceIngested, Sources: []string{"gmail:inbox"}})

	// The same session reached through another key of its scope.
	got := g.SessionContent(WithTaintScope(context.Background(), NewTaintScope("L9", LeaseBinding{RunID: "R"}, "", "")))
	if !got.Tracked || !slices.Equal(got.Classes, []SourceClass{SourceIngested}) {
		t.Fatalf("content = %+v", got)
	}
	names, unnamed := got.SourcesOf(SourceIngested)
	if unnamed || !slices.Equal(names, []string{"gmail:inbox", "ingress:odoo-sale-order"}) {
		t.Fatalf("ingested sources = %v unnamed=%v", names, unnamed)
	}
	// No session on ctx, the gate off: untracked, never "consumed nothing".
	if c := g.SessionContent(context.Background()); c.Tracked {
		t.Fatalf("zero scope must be untracked: %+v", c)
	}
	var off *RuleOfTwoGate
	if c := off.SessionContent(WithTaintScope(context.Background(), s)); c.Tracked {
		t.Fatalf("nil gate must be untracked: %+v", c)
	}
	if c := (UntrackedSessionContent{}).SessionContent(context.Background()); c.Tracked {
		t.Fatal("untracked reader tracked")
	}
	var e *ToolExecutor
	if _, ok := e.SessionContent().(UntrackedSessionContent); !ok {
		t.Fatal("an executor without a gate must hand out the untracked reader")
	}
}

func TestRecordSourceName_FromTheSourcePrincipalStamp(t *testing.T) {
	cases := map[string][]string{
		"gmail:inbox":    {"finance", ProvenanceSourceTagPrefix + "source:gmail:inbox"},
		"ingress:odoo-x": {ProvenanceSourceTagPrefix + SourcePrincipal("ingress", "odoo-x").WriterID()},
		"":               {ProvenanceSourceTagPrefix + "assistant"},
		" ":              nil,
	}
	for want, tags := range cases {
		if want == " " {
			want = ""
		}
		if got := RecordSourceName(tags); got != want {
			t.Errorf("RecordSourceName(%v) = %q, want %q", tags, got, want)
		}
	}
	// The evidence source id and the memory writer name the same source.
	ev := Evidence{SourceID: "ingress:odoo-x", NamespaceID: "default"}
	if got := SourceNameOfWriter(EvidenceSourcePrincipal(ev).WriterID()); got != ev.SourceID {
		t.Fatalf("round trip = %q", got)
	}
}

func TestContentSourceReport_UnreportedIsUnnamedAndEmptyIsNothing(t *testing.T) {
	_, r := WithContentSourceReport(context.Background())
	if c := r.Consumption(SourceIngested, nil); !c.Unnamed {
		t.Fatalf("a tool that reports nothing must leave its content unnamed: %+v", c)
	}
	ctx, r := WithContentSourceReport(context.Background())
	ReportContentSources(ctx, false)
	if c := r.Consumption(SourceIngested, nil); c.Unnamed || len(c.Sources) != 0 {
		t.Fatalf("an empty report carries nothing: %+v", c)
	}
	ReportContentSources(ctx, false, "b", "a", "b")
	ReportContentSources(ctx, false, "")
	if c := r.Consumption(SourceIngested, nil); !c.Unnamed || !slices.Equal(c.Sources, []string{"a", "b"}) {
		t.Fatalf("report = %+v", c)
	}
	ReportContentSources(context.Background(), true, "x") // no report on ctx: a no-op
}

type reportingKernelTool struct {
	name    string
	sources []string
	report  bool
}

func (k reportingKernelTool) Spec() SystemTool { return SystemTool{Name: k.name} }
func (k reportingKernelTool) Call(ctx context.Context, _ KernelToolCall) ([]byte, error) {
	if k.report {
		ReportContentSources(ctx, false, k.sources...)
	}
	return []byte(`{}`), nil
}
func (k reportingKernelTool) ResultSource() SourceClass { return SourceIngested }

func TestExecute_RecordsTheSourceOfEveryResult(t *testing.T) {
	g := newGate(t)
	e := ruleOfTwoExec(t, &recordingApproval{approve: true}, &fakeHandler{result: []byte(`{"ok":true}`)}, g)
	e.KernelTools = []KernelTool{
		reportingKernelTool{name: "records_named", sources: []string{"ingress:odoo-sale-order"}, report: true},
		reportingKernelTool{name: "records_silent"},
	}
	s := NewTaintScope("L", LeaseBinding{SessionID: "S"}, "", "")
	ctx := WithTaintScope(context.Background(), s)
	e.Execute(ctx, ToolCallRequest{AgentID: "a", ToolName: "records_named"})
	e.Execute(ctx, ToolCallRequest{AgentID: "a", ToolName: "crm_read", ArgsJSON: []byte(`{}`)})
	c := g.SessionContent(ctx)
	names, unnamed := c.SourcesOf(SourceIngested)
	if unnamed || !slices.Equal(names, []string{"ingress:odoo-sale-order"}) {
		t.Fatalf("ingested = %v unnamed=%v (%+v)", names, unnamed, c)
	}
	if tools, _ := c.SourcesOf(SourceTool); !slices.Equal(tools, []string{"crm_read"}) {
		t.Fatalf("a tool result is named by its tool: %+v", c)
	}
	// A kernel tool that names nothing leaves its content unnamed (fail closed).
	e.Execute(ctx, ToolCallRequest{AgentID: "a", ToolName: "records_silent"})
	if _, unnamed := g.SessionContent(ctx).SourcesOf(SourceIngested); !unnamed {
		t.Fatal("an unreported kernel-tool result must be unnamed")
	}
}
