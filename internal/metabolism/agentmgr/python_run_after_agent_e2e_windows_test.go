//go:build windows

package agentmgr

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/pyenv"
	"github.com/cambrian-sh/core/internal/pyrun"
	"github.com/cambrian-sh/core/internal/sandbox"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

// ENG-3074 end to end on Windows: an agent booted through the REAL agent launch
// path grants the agents' runtime capability on agents/, prompts/ and skills/
// inside the hidden kernel directory. A sandboxed Python run on the same kernel
// directory afterwards — a method run and an exploratory (run_python) run —
// must still start (hide_state enforced) and must not read those folders. The
// existing pyrun e2e tests never booted an agent first, which is why the bug
// was found only live (every method run refused "missing hide_state").

// buildFakePython builds pyrun's protocol-following stand-in interpreter
// (internal/pyrun/testdata/fakepython) into its own directory.
func buildFakePython(t *testing.T) pyenv.Interpreter {
	t.Helper()
	g, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not on PATH")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "python.exe")
	cmd := exec.Command(g, "build", "-o", exe, "../../pyrun/testdata/fakepython")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fakepython: %v\n%s", err, out)
	}
	return pyenv.Interpreter{Path: exe, Home: dir}
}

func TestE2E_PythonRunsStartAfterAnAgentBootedInTheSameKernelDir(t *testing.T) {
	if testing.Short() {
		t.Skip("launches real subprocesses; skipped in -short")
	}
	root := e2eRoot(t)
	kernel := filepath.Join(root, "kernel")
	configs := filepath.Join(kernel, "configs")
	agentFiles := []string{
		filepath.Join(kernel, "agents", "chat_agent.py"),
		filepath.Join(kernel, "prompts", "chat_agent", "v1.md"),
		filepath.Join(kernel, "skills", "summarise", "SKILL.md"),
	}
	for _, f := range append([]string{filepath.Join(configs, "secret.key")}, agentFiles...) {
		mustWrite(t, f)
	}
	agentWork := filepath.Join(root, "w")
	sb := NewAgentSandbox(AgentSandboxOptions{
		WorkRoot: agentWork, KernelDir: kernel, KernelStatePaths: []string{configs},
		RuntimeReadPaths: []string{filepath.Join(kernel, "agents"), filepath.Join(kernel, "prompts"), filepath.Join(kernel, "skills")},
	})
	if !slices.Contains(planAgent(sb).Mechanisms, sandbox.MechanismAppContainer) {
		t.Skip("no AppContainer on this host: the runtime capability is not used")
	}

	// 1. Boot an agent: its launch grants agents/, prompts/, skills/ to the
	// agents' runtime capability, and the agent reads them.
	im := NewInstanceManager("127.0.0.1:1")
	im.SetAgentContainment(AgentContainment{Sandbox: sb})
	im.SetAgentTransport(AgentTransport{KernelSocket: listenKernelSocketForTest})
	im.SetEnvExtras([]string{"AGENTMGR_CHAOS_HELPER=probe",
		"AGENTMGR_PROBE_READ=" + strings.Join(agentFiles, string(os.PathListSeparator))})
	exe := probeExe(t, root)
	def := &domain.AgentDefinition{ID: "probe", Runtime: domain.RuntimeBinary, ExecPath: exe,
		Dir: filepath.Dir(exe), TrustTier: "first-party"}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	inst, err := im.GetOrBootInstance(ctx, def, "")
	if err != nil {
		t.Fatalf("boot: %v", err)
	}
	im.mu.Lock()
	pe := im.exits[inst.ID]
	im.mu.Unlock()
	// The agent stays up while the runs start (the live order); its cleanup
	// is waited for so the scratch is gone before the root is removed.
	defer func() {
		im.EvictInstance(inst.ID)
		select {
		case <-pe.done:
		case <-time.After(30 * time.Second):
			t.Error("the evicted agent did not exit")
		}
	}()
	if err := waitHealthy(ctx, inst.SocketPath, 10*time.Second); err != nil {
		t.Fatalf("agent not healthy: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(inst.SocketPath), "probe.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rep probeReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	for _, f := range agentFiles {
		if rep.Read[f] != "ok" {
			t.Fatalf("the agent cannot read its read path %s: %s", f, rep.Read[f])
		}
	}

	// 2. Sandboxed Python runs on the same kernel directory, with the methods
	// policy's shape (app.methodsSandboxPolicy): the kernel directory, the agent
	// work root and the methods work root hidden, kernel-only, refuse.
	methods := filepath.Join(root, "methods")
	tp := sandbox.TierPolicy{OnUnavailable: sandbox.OnUnavailableRefuse, Runner: sandbox.RunnerNative,
		ConfineFS: true, HideState: true, DenyNetwork: true, MemoryMB: 512, CPUTimeSec: 60,
		MaxProcesses: 8, MaxTasks: 64, ScratchMB: 256}
	third := tp
	third.LowPrivilege = true
	runner, err := pyrun.New(pyrun.Options{
		Policy: &sandbox.Policy{
			DefaultTier: sandbox.TierThirdParty,
			Tiers:       map[sandbox.Tier]sandbox.TierPolicy{sandbox.TierFirstParty: tp, sandbox.TierThirdParty: third},
			WorkRoot:    filepath.Join(methods, "runs"),
			WorkdirEnv:  pyrun.WorkdirEnv(runtime.GOOS),
			HidePaths:   []string{kernel, agentWork, methods},
		},
		Python:        fixedPythonEnv{pi: buildFakePython(t)},
		Stager:        stagedinputs.New(stagedinputs.Config{Root: filepath.Join(methods, "staged"), MaxFiles: 8, MaxTotalBytes: 1 << 20}, nil),
		Limits:        domain.SandboxedRunLimits{CPUTime: time.Minute, WallClock: 2 * time.Minute, MemoryMB: 512},
		MaxConcurrent: 2, MaxQueued: 4, MaxOutputBytes: 1 << 20, MaxArtifactBytes: 1 << 20,
		WorkerBatchWallClock: 30 * time.Second, WorkerIdle: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()

	var lines strings.Builder
	outputs := []domain.SandboxedOutputField{{Name: "ok", Type: "boolean"}}
	lines.WriteString("#fixture: set ok=true\n")
	for _, f := range agentFiles {
		lines.WriteString("#fixture: read " + f + "\n")
		outputs = append(outputs, domain.SandboxedOutputField{Name: "read:" + f, Type: "boolean"})
	}
	for _, kind := range []domain.SandboxedRunKind{domain.SandboxedRunMethod, domain.SandboxedRunExploratory} {
		res, err := runner.Run(ctx, domain.SandboxedRunRequest{Kind: kind, Label: "test:after-agent@1",
			Script: lines.String(), Outputs: outputs})
		if err != nil || res.Status != domain.SandboxedRunSucceeded {
			t.Fatalf("%s run after an agent boot: status=%s cause=%q err=%v\ncontainment: %s\nstderr: %s",
				kind, res.Status, res.Cause, err, res.Containment, res.Stderr)
		}
		if !strings.Contains(res.Containment, sandbox.MechanismAppContainer) || !strings.Contains(res.Containment, string(sandbox.ControlHideState)) {
			t.Errorf("%s containment %q: want the AppContainer with hide_state", kind, res.Containment)
		}
		for _, f := range agentFiles {
			var read bool
			if e := json.Unmarshal(res.Outputs["read:"+f], &read); e != nil || read {
				t.Errorf("%s run read the agents' read path %s (%s)", kind, f, res.Outputs["read:"+f])
			}
		}
	}
}
