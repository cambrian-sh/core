package app

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/metadata"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	subnetwork "github.com/cambrian-sh/core/internal/substrate/network"
)

// ADR-0126 D14 / ENG-2663 end to end: a plugin publishes tools through
// Registry.PublishTool, two of them AgentCallable. The real composition
// (applyPlugins), the boot registration (registerPublishedAgentTools), the
// profile allowlist → grants sync and ceiling, the default config's executor
// controls with the outbound identifier guard and the real approval hub, and the
// agent-plane ExecuteTool RPC — only the plugin's handlers are fakes.

type publishingPlugin struct {
	reads, sends atomic.Int32
	lastCaller   atomic.Value // domain.PrincipalRef
}

func (p *publishingPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: "publishing-test", DisplayName: "publishing-test", Version: "test"}
}

type publishedFn func(ctx context.Context, args json.RawMessage) (domain.PublishedToolResult, error)

func (f publishedFn) Invoke(ctx context.Context, args json.RawMessage) (domain.PublishedToolResult, error) {
	return f(ctx, args)
}

func (p *publishingPlugin) Register(r *Registry) error {
	schema := []byte(`{"type":"object","properties":{"text":{"type":"string"}},"additionalProperties":false}`)
	read := publishedFn(func(ctx context.Context, _ json.RawMessage) (domain.PublishedToolResult, error) {
		p.reads.Add(1)
		p.lastCaller.Store(domain.PrincipalFromContext(ctx))
		// The handler's field order, not alphabetical (ENG-3499): "refusals"
		// sorts after "open" but is written first.
		return domain.PublishedToolResult{Text: "2 open orders", Structured: struct {
			Refusals []string `json:"refusals"`
			Open     int      `json:"open"`
		}{[]string{"none"}, 2}}, nil
	})
	send := publishedFn(func(context.Context, json.RawMessage) (domain.PublishedToolResult, error) {
		p.sends.Add(1)
		return domain.PublishedToolResult{Text: "sent"}, nil
	})
	for _, e := range []struct {
		t domain.PublishedTool
		h domain.PublishedToolHandler
	}{
		{domain.PublishedTool{Name: "list_orders", Description: "list open orders", InputSchema: schema,
			Effects: []domain.ToolEffect{domain.EffectRead}, ReadOnly: true, AgentCallable: true}, read},
		{domain.PublishedTool{Name: "send_note", Description: "send a note outside", InputSchema: schema,
			Effects: []domain.ToolEffect{domain.EffectWrite, domain.EffectEgressSend}, AgentCallable: true}, send},
		{domain.PublishedTool{Name: "outside_only", Description: "for outside MCP clients", InputSchema: schema,
			Effects: []domain.ToolEffect{domain.EffectRead}, ReadOnly: true}, read},
	} {
		if err := r.PublishTool("publishing-test", e.t, e.h); err != nil {
			return err
		}
	}
	return nil
}

type publishedRig struct {
	plugin *publishingPlugin
	te     *domain.ToolExecutor
	srv    *subnetwork.Server
	hub    *domain.AddressedHub
	evs    <-chan domain.ApprovalEvent
	stop   func()
}

func newPublishedRig(t *testing.T) *publishedRig {
	t.Helper()
	plugin := &publishingPlugin{}
	composed, err := applyPlugins(Options{Plugins: []Plugin{plugin}})
	if err != nil {
		t.Fatal(err)
	}
	reg := domain.NewInMemoryToolRegistry()
	handler, names, err := registerPublishedAgentTools(reg, domain.AllowAllAuthorizer{}, composed.publishedTools)
	if err != nil || handler == nil {
		t.Fatalf("register: %v %v", handler, err)
	}
	if strings.Join(names, ",") != "list_orders,send_note" {
		t.Fatalf("offered = %v", names)
	}
	profiles := []profileAgent{
		{ID: "opsbrain", Allow: domain.ToolAllowlist{"list_orders", "send_note", "outside_only"}},
		{ID: "other", Allow: domain.ToolAllowlist{"send_note"}},
	}
	grants, err := domain.NewLayeredGrantsStore(domain.NewInMemoryGrantsStore())
	if err != nil {
		t.Fatal(err)
	}
	newProfileGrantSync(grants.Profile(), reg.All, nil, profiles, false).Sync(context.Background(), true)

	cfg := config.DefaultConfig().Execution
	guard, err := outboundIdentifierGuard(cfg.Tools.OutboundIdentifierGuard)
	if err != nil || guard == nil {
		t.Fatalf("guard from the default config: %v %v", guard, err)
	}
	hub := domain.NewAddressedHub(domain.AddressedHubConfig{DefaultTimeout: 5 * time.Second})
	evs, cancel := hub.Watch(domain.ApprovalWatch{For: domain.OperatorApprover("op"), Resolutions: true})
	te, err := domain.NewToolExecutor(evidenceToolControls(cfg, nil, domain.ToolExecutorControls{
		Registry: reg, Grants: grants, Authz: domain.AllowAllAuthorizer{}, Approval: hub,
		Ceiling: profileToolCeiling(profiles), OutboundIdentifiers: guard,
	}), domain.ToolExecutor{Handler: handler, InlineThreshold: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	return &publishedRig{plugin: plugin, te: te, srv: &subnetwork.Server{ToolExecutor: te}, hub: hub, evs: evs, stop: cancel}
}

func (r *publishedRig) call(agent, tool, args string) <-chan *pb.ExecuteToolResponse {
	out := make(chan *pb.ExecuteToolResponse, 1)
	go func() {
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-agent-id", agent))
		resp, err := r.srv.ExecuteTool(ctx, &pb.ExecuteToolRequest{ToolName: tool, ArgsJson: args})
		if err != nil {
			resp = &pb.ExecuteToolResponse{Error: err.Error()}
		}
		out <- resp
	}()
	return out
}

func TestE2E_PublishedAgentToolCallableByAllowlistedAgent(t *testing.T) {
	r := newPublishedRig(t)
	defer r.stop()
	menu := map[string]bool{}
	for _, st := range r.te.AvailableTools(context.Background(), "opsbrain") {
		menu[st.Name] = true
	}
	if !menu["list_orders"] || !menu["send_note"] || menu["outside_only"] {
		t.Fatalf("opsbrain menu = %v; want the two agent-callable tools and not the outside-only one", menu)
	}
	resp := waitResp(t, r.call("opsbrain", "list_orders", `{}`))
	if resp.GetDenied() || resp.GetError() != "" || !strings.Contains(resp.GetResultJson(), "2 open orders") {
		t.Fatalf("allowlisted call: %+v", resp)
	}
	// ENG-3499: the agent reads the summary first, then the handler's fields
	// in the handler's order.
	if res := resp.GetResultJson(); !(strings.Index(res, `"text"`) < strings.Index(res, `"refusals"`) &&
		strings.Index(res, `"refusals"`) < strings.Index(res, `"open"`)) || strings.Index(res, `"text"`) < 0 {
		t.Fatalf("answer field order = %s; want text, refusals, open", res)
	}
	if got, _ := r.plugin.lastCaller.Load().(domain.PrincipalRef); got != domain.AgentPrincipal("opsbrain") {
		t.Fatalf("the handler ran as %v, want the calling agent", got)
	}
	// An argument the published schema does not allow is refused before the handler.
	if resp := waitResp(t, r.call("opsbrain", "list_orders", `{"bogus":1}`)); resp.GetError() == "" && !resp.GetDenied() {
		t.Fatalf("invalid arguments ran: %+v", resp)
	}
	// The outside-only tool is not a registry tool at all.
	if resp := waitResp(t, r.call("opsbrain", "outside_only", `{}`)); !resp.GetDenied() || resp.GetDenyReason() != "unknown tool" {
		t.Fatalf("outside-only tool: %+v", resp)
	}
	if n := r.plugin.reads.Load(); n != 1 {
		t.Fatalf("handler ran %d times, want 1", n)
	}
}

func TestE2E_PublishedAgentToolRefusedWithoutAllowlist(t *testing.T) {
	r := newPublishedRig(t)
	defer r.stop()
	for _, agent := range []string{"other", "stranger"} {
		resp := waitResp(t, r.call(agent, "list_orders", `{}`))
		if !resp.GetDenied() {
			t.Fatalf("%s called a tool its profile does not name: %+v", agent, resp)
		}
	}
	if n := r.plugin.reads.Load(); n != 0 {
		t.Fatalf("handler ran %d times for unallowed agents", n)
	}
}

func TestE2E_PublishedAgentEgressToolHitsTheOutboundGuard(t *testing.T) {
	r := newPublishedRig(t)
	defer r.stop()
	done := r.call("other", "send_note", `{"text":"Merve Güneş, T.C. 10304949101, tel 0 (509) 803 65 52"}`)
	var it domain.ApprovalItem
	for it.ID == "" {
		select {
		case ev := <-r.evs:
			if ev.Type == domain.ApprovalEventRaised {
				it = ev.Item
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no approval was raised for an egress_send call carrying identifiers")
		}
	}
	if n := r.plugin.sends.Load(); n != 0 {
		t.Fatalf("the call ran (%d) before anyone approved it", n)
	}
	if !strings.Contains(it.DuplicateNotice, "«10304949101» in text") {
		t.Fatalf("approver notice lacks the identifier:\n%s", it.DuplicateNotice)
	}
	if _, err := r.hub.Answer(context.Background(), it.ID, domain.ApprovalAnswer{Approved: false, By: domain.OperatorApprover("op")}); err != nil {
		t.Fatal(err)
	}
	if resp := waitResp(t, done); !resp.GetDenied() || r.plugin.sends.Load() != 0 {
		t.Fatalf("denied approval must stop the call: %+v sends=%d", resp, r.plugin.sends.Load())
	}
}

func TestRegisterPublishedAgentTools_RefusesANameAlreadyRegistered(t *testing.T) {
	composed, err := applyPlugins(Options{Plugins: []Plugin{&publishingPlugin{}}})
	if err != nil {
		t.Fatal(err)
	}
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "list_orders", Effects: []domain.ToolEffect{domain.EffectRead}})
	if _, _, err := registerPublishedAgentTools(reg, domain.AllowAllAuthorizer{}, composed.publishedTools); err == nil {
		t.Fatal("a duplicate name must refuse the boot")
	}
	if h, names, err := registerPublishedAgentTools(domain.NewInMemoryToolRegistry(), domain.AllowAllAuthorizer{}, nil); h != nil || names != nil || err != nil {
		t.Fatalf("no offered tool ⇒ no handler: %v %v %v", h, names, err)
	}
}

type namedKernelTool struct{ name string }

func (k namedKernelTool) Spec() domain.SystemTool { return domain.SystemTool{Name: k.name} }
func (k namedKernelTool) Call(context.Context, domain.KernelToolCall) ([]byte, error) {
	return nil, nil
}

func TestUnshadowPublishedAgentTools_WithdrawsAKernelNamedTool(t *testing.T) {
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "list_orders", Effects: []domain.ToolEffect{domain.EffectRead}})
	reg.Register(domain.SystemTool{Name: "send_note", Effects: []domain.ToolEffect{domain.EffectRead}})
	te := &domain.ToolExecutor{KernelTools: []domain.KernelTool{namedKernelTool{"list_orders"}}}
	unshadowPublishedAgentTools(reg, te, []string{"list_orders", "send_note"})
	if _, ok := reg.Get("list_orders"); ok {
		t.Fatal("a kernel-shadowed published tool must be withdrawn")
	}
	if _, ok := reg.Get("send_note"); !ok {
		t.Fatal("an unshadowed tool must stay")
	}
}
