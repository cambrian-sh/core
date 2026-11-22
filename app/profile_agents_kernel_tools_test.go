package app

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/exploratory"
)

// nopPythonRun satisfies domain.SandboxedPythonRun; the boot check never runs code.
type nopPythonRun struct{ domain.SandboxedPythonRun }

// bootWarnings runs a boot sync and returns the allowlist warning lines it logged.
func bootWarnings(t *testing.T, s *profileGrantSync) []string {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	s.Sync(context.Background(), true)
	var out []string
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.Contains(l, "match no registered tool") {
			out = append(out, l)
		}
	}
	return out
}

// ENG-2670: run_python is a kernel tool offered to an agent whose allowlist names
// it (ADR-0164 D4), not a registry tool. The boot check must not report it as
// matching nothing, and must still report an entry that really matches nothing.
func TestProfileGrantSync_BootCheckCountsKernelTools(t *testing.T) {
	ctx := context.Background()
	tool, err := exploratory.New(exploratory.Deps{
		Run:        nopPythonRun{},
		LeaseAgent: func(domain.LeaseID) (string, bool) { return "data-analyst", true },
		IsChild:    func(domain.LeaseID) bool { return false },
		Manifest: func(context.Context, string) (*domain.AgentManifest, error) {
			return &domain.AgentManifest{ToolAllowlist: []string{exploratory.ToolName, "mcp:sqlite/*"}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "mcp:fs/read_file"})
	grants := domain.NewInMemoryGrantsStore()
	te, err := domain.NewToolExecutor(domain.ToolExecutorControls{
		Registry: reg, Grants: grants, Authz: domain.AllowAllAuthorizer{},
	}, domain.ToolExecutor{KernelTools: []domain.KernelTool{tool}})
	if err != nil {
		t.Fatal(err)
	}
	profiles := []profileAgent{{ID: "data-analyst", Allow: domain.ToolAllowlist{exploratory.ToolName, "mcp:sqlite/*", "mcp:fs/*"}}}

	// As boot wires it: the executor's kernel tool specs are the second source.
	warns := bootWarnings(t, newProfileGrantSync(grants, reg.All, te.KernelToolSpecs, profiles, true))
	if len(warns) != 1 {
		t.Fatalf("want one warning (mcp:sqlite/*), got %d: %v", len(warns), warns)
	}
	if strings.Contains(warns[0], exploratory.ToolName) || !strings.Contains(warns[0], "mcp:sqlite/*") {
		t.Fatalf("warning names the wrong entries: %s", warns[0])
	}
	// The kernel tool grants nothing through the store; it is offered by its own path.
	got, _ := grants.GrantsFor(ctx, "data-analyst")
	if names := grantNames(got); len(names) != 1 || names[0] != "mcp:fs/read_file" {
		t.Fatalf("grants = %v, want only the registry tool", names)
	}
	offered := false
	for _, s := range te.KernelToolSpecsFor(ctx, "lease-1") {
		offered = offered || s.Name == exploratory.ToolName
	}
	if !offered {
		t.Fatal("run_python is not offered to the allowlisted agent")
	}

	// Without the kernel tool source the old false warning comes back: the
	// wiring, not the allowlist, is what makes the difference.
	warns = bootWarnings(t, newProfileGrantSync(domain.NewInMemoryGrantsStore(), reg.All, nil, profiles, true))
	if len(warns) != 1 || !strings.Contains(warns[0], exploratory.ToolName) {
		t.Fatalf("without kernel tools run_python should be reported: %v", warns)
	}
}
