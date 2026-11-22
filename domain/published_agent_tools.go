package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// ─────────────────────────────────────────────────────────────────────────────
// Published tools offered to Cambrian's own agents (ADR-0126 D14, ENG-2663).
//
// A plugin marks a published tool AgentCallable; the composition root builds
// one PublishedToolDispatch from the composed surface, registers its Tools() in
// the kernel tool registry and hands the dispatch to the tool executor as its
// default Handler. An internal call is then one more registry tool: it resolves,
// is validated, granted, effect- and scope-checked, approved and guarded by the
// executor exactly like any other (ADR-0039) — there is no second tool pathway
// (AGENTS.md §4.3). The dispatch only binds the caller's identity onto the
// context the published handler reads, and renders its result.
// ─────────────────────────────────────────────────────────────────────────────

// ErrPublishedAgentTool reports a published tool that cannot be offered to
// internal agents.
var ErrPublishedAgentTool = errors.New("published agent tool")

// AgentTool is the kernel tool registry's view of a published tool: the same
// name, description, schema and effects, so the internal menu and the outside
// listing describe one tool.
func (t PublishedTool) AgentTool() SystemTool {
	return SystemTool{
		Name:        t.Name,
		Description: t.Description,
		Schema:      append([]byte(nil), t.InputSchema...),
		Effects:     append([]ToolEffect(nil), t.Effects...),
	}
}

// PublishedToolDispatch serves the AgentCallable published tools for the tool
// executor (ToolHandler). Build it with NewPublishedToolDispatch.
type PublishedToolDispatch struct {
	authz    Authorizer
	tools    []SystemTool
	handlers map[string]PublishedToolHandler
}

// NewPublishedToolDispatch keeps the AgentCallable entries of surface. authz is
// the decision point the caller's read predicate is resolved from; it is
// required (AGENTS.md §2.3) — pass AllowAllAuthorizer{} for the OSS default.
// A MachineOnly tool marked AgentCallable, or two entries of one name, refuse.
func NewPublishedToolDispatch(authz Authorizer, surface PublishedToolSurface) (*PublishedToolDispatch, error) {
	if authz == nil {
		return nil, fmt.Errorf("%w: an authorizer is required (pass AllowAllAuthorizer{} for the OSS default explicitly)", ErrPublishedAgentTool)
	}
	d := &PublishedToolDispatch{authz: authz, handlers: map[string]PublishedToolHandler{}}
	for _, e := range surface {
		if !e.Tool.AgentCallable {
			continue
		}
		if e.Tool.MachineOnly {
			return nil, fmt.Errorf("%w: %q (plugin %q) is machine-only and cannot also be agent-callable", ErrPublishedAgentTool, e.Tool.Name, e.Owner)
		}
		if e.Handler == nil {
			return nil, fmt.Errorf("%w: %q (plugin %q) has no handler", ErrPublishedAgentTool, e.Tool.Name, e.Owner)
		}
		if _, dup := d.handlers[e.Tool.Name]; dup {
			return nil, fmt.Errorf("%w: %q is offered twice", ErrPublishedAgentTool, e.Tool.Name)
		}
		d.handlers[e.Tool.Name] = e.Handler
		d.tools = append(d.tools, e.Tool.AgentTool())
	}
	return d, nil
}

// Tools returns the registry entries to register, in surface order.
func (d *PublishedToolDispatch) Tools() []SystemTool {
	if d == nil {
		return nil
	}
	return append([]SystemTool(nil), d.tools...)
}

// Empty reports whether no tool was offered (the executor then keeps no
// default handler).
func (d *PublishedToolDispatch) Empty() bool { return d == nil || len(d.handlers) == 0 }

// publishedAgentResult is what the calling model sees: the handler's text and
// its structured answer, plus the receipt handle when there is one.
type publishedAgentResult struct {
	Text       string `json:"text,omitempty"`
	Structured any    `json:"structured,omitempty"`
	ReceiptRef string `json:"receipt_ref,omitempty"`
}

// Execute implements ToolHandler. The executor has already authorized the
// call; this binds the caller onto ctx the way a kernel-served tool runs
// (ToolExecutor.runKernelTool): the agent's principal — never one from the
// arguments (ADR-0126 D4) — the agent surface unless the turn carries one, the
// decision point, and the agent's own read predicate (AGENTS.md §2.4).
func (d *PublishedToolDispatch) Execute(ctx context.Context, call ToolCall) ([]byte, error) {
	h, ok := d.handlers[call.ToolName]
	if !ok {
		return nil, fmt.Errorf("no handler for tool %q", call.ToolName)
	}
	var principal PrincipalRef
	switch {
	case call.System:
		principal = SystemPrincipal
	case call.AgentID != "":
		principal = AgentPrincipal(call.AgentID)
	default:
		return nil, errors.New("anonymous principal: refusing a published tool call with no caller")
	}
	surface := SurfaceFromContextOr(ctx, SurfaceRef{Kind: SurfaceAgent})
	eff, dec := d.authz.ReadFilter(ctx, principal, surface)
	if eff == nil {
		return nil, fmt.Errorf("read access refused: %s", dec.Explain())
	}
	ctx = WithPrincipal(ctx, principal)
	ctx = WithSurface(ctx, surface)
	ctx = WithAuthorizer(ctx, d.authz)
	ctx = WithScope(ctx, eff)
	res, err := h.Invoke(ctx, json.RawMessage(call.ArgsJSON))
	if err != nil {
		return nil, err
	}
	return json.Marshal(publishedAgentResult{Text: res.Text, Structured: res.Structured, ReceiptRef: res.ReceiptRef})
}
