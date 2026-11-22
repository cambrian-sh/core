//go:build windows

package app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/integrations"
	"github.com/cambrian-sh/core/internal/procenv"
	"github.com/cambrian-sh/core/internal/sandbox"
)

// ENG-2667 end to end through the boot mapping: a third-party server whose
// config declares sandbox.root (the e2e filesystem server) is launched by
// sandbox.Start from the Spec mcpServerFromConfig resolves, and a real process
// on the low-integrity token writes into that root; a server without the
// declaration still cannot. A root over the kernel's config directory (a
// default hide path) is refused.
func TestE2E_DeclaredSandboxRootIsWritableForAConfinedServer(t *testing.T) {
	cat, err := integrations.Load("")
	if err != nil {
		t.Fatal(err)
	}
	configDir := t.TempDir()
	policy := sandboxPolicyFromConfig(config.MCPSandboxConfig{WorkRoot: t.TempDir(), HidePaths: []string{configDir}}, cat, nil)
	cmdExe := filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")

	launch := func(root, target string) error {
		sc := mcpServerFromConfig(config.MCPServerConfig{
			ID: "filesystem", Transport: "stdio", Endpoint: cmdExe,
			Sandbox: &config.MCPServerSandboxConfig{Network: "egress", Root: root},
		}, policy)
		if sc.Sandbox.Tier != sandbox.TierThirdParty || sc.Sandbox.Server.Root != root {
			t.Fatalf("spec not mapped: %+v", sc.Sandbox)
		}
		proc, _, err := sandbox.Start(context.Background(), sc.Sandbox, sandbox.Command{
			Path: cmdExe, Args: []string{"/c", "echo ok>" + target}, Env: procenv.ServerEnv(nil, nil),
		})
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, proc)
		_ = proc.Close()
		return nil
	}

	root := t.TempDir()
	inRoot := filepath.Join(root, "approved.txt")
	if err := launch(root, inRoot); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(inRoot); err != nil || !strings.HasPrefix(string(b), "ok") {
		t.Fatalf("the confined server could not write its declared root: %q %v", b, err)
	}

	undeclared := t.TempDir()
	notThere := filepath.Join(undeclared, "denied.txt")
	if err := launch("", notThere); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(notThere); !os.IsNotExist(err) {
		t.Fatalf("a server without a declared root wrote outside its workdir: %v", err)
	}

	if err := launch(configDir, filepath.Join(configDir, "x.txt")); err == nil ||
		!strings.Contains(err.Error(), "hidden kernel path") {
		t.Fatalf("a root over the kernel's config must be refused: %v", err)
	}
}
