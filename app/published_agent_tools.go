package app

import (
	"fmt"
	"log/slog"

	"github.com/cambrian-sh/core/domain"
)

// registerPublishedAgentTools offers the AgentCallable published tools to
// Cambrian's own agents (ADR-0126 D14, ENG-2663). Their declarations enter the
// kernel tool registry — so the profile allowlist expands over them, the menu
// and find_tools list them, and every executor control applies — and the
// returned handler serves them as the tool executor's default Handler.
//
// The handler is nil when no plugin offered a tool (typed-nil discipline: the
// executor then keeps no default handler, as before). A name already in the
// registry refuses the boot, as Registry.PublishTool refuses a duplicate
// published name: two tools of one name is two answers to one question.
func registerPublishedAgentTools(reg *domain.InMemoryToolRegistry, authz domain.Authorizer, surface domain.PublishedToolSurface) (domain.ToolHandler, []string, error) {
	dispatch, err := domain.NewPublishedToolDispatch(authz, surface)
	if err != nil {
		return nil, nil, err
	}
	if dispatch.Empty() {
		return nil, nil, nil
	}
	var names []string
	for _, st := range dispatch.Tools() {
		if _, dup := reg.Get(st.Name); dup {
			return nil, nil, fmt.Errorf("published agent tool %q: a tool of that name is already registered", st.Name)
		}
		reg.Register(st)
		if _, ok := reg.Get(st.Name); !ok {
			// Register logs and drops an invalid declaration (an effect outside
			// the closed set); a tool the menu cannot hold must not boot silently.
			return nil, nil, fmt.Errorf("published agent tool %q was refused by the tool registry", st.Name)
		}
		names = append(names, st.Name)
	}
	slog.Info("ADR-0126 D14: published tools offered to internal agents", "tools", names)
	return dispatch, names, nil
}

// unshadowPublishedAgentTools removes a published agent tool whose name a
// kernel-served tool also uses. Kernel tools resolve before the registry
// (ToolExecutor.Execute), so such a registry entry would be listed but never
// reached; removing it keeps the menu honest and fails closed. Run after every
// kernel tool is wired.
func unshadowPublishedAgentTools(reg *domain.InMemoryToolRegistry, te *domain.ToolExecutor, names []string) {
	if len(names) == 0 || te == nil {
		return
	}
	kernel := map[string]bool{}
	for _, s := range te.KernelToolSpecs() {
		kernel[s.Name] = true
	}
	for _, n := range names {
		if kernel[n] {
			slog.Error("ADR-0126 D14: a published agent tool shares its name with a kernel tool; "+
				"the kernel tool wins, the published one is withdrawn from internal agents", "tool", n)
			reg.Remove(n)
		}
	}
}
