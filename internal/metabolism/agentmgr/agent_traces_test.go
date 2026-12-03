package agentmgr

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ENG-3497: with the run trace on, a sandboxed instance's CAMBRIAN_TRACE_DIR is
// its scratch trace/ folder; with it off the variable is not set at all.
func TestAgentWorkdirEnv_TraceInScratchOnlyWhenOn(t *testing.T) {
	for _, goos := range []string{"windows", "linux"} {
		if got := agentWorkdirEnv(goos, true)[AgentTraceEnv]; got != AgentTraceDir {
			t.Errorf("%s, trace on: %s = %q, want %q", goos, AgentTraceEnv, got, AgentTraceDir)
		}
		if _, ok := agentWorkdirEnv(goos, false)[AgentTraceEnv]; ok {
			t.Errorf("%s, trace off: %s is set", goos, AgentTraceEnv)
		}
	}
	if _, ok := NewAgentSandbox(AgentSandboxOptions{}).Policy().WorkdirEnv[AgentTraceEnv]; ok {
		t.Error("a sandbox without a trace dir points agents at a scratch trace folder")
	}
	if got := NewAgentSandbox(AgentSandboxOptions{TraceDir: t.TempDir()}).Policy().WorkdirEnv[AgentTraceEnv]; got != AgentTraceDir {
		t.Errorf("a sandbox with a trace dir: %s = %q", AgentTraceEnv, got)
	}
}

// The kernel copies only regular top-level *.jsonl files, names them itself
// (agent-<agent>-<instance>-…), and never overwrites a file already there.
func TestCopyTraceFiles_RegularJSONLOnlyUnderKernelNames(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(src, "agent-worker-20261203T110000Z-42.jsonl"), `{"name":"chat"}`+"\n")
	write(filepath.Join(src, "notes.txt"), "not a trace")
	write(filepath.Join(src, "sub", "deep.jsonl"), "nested: not collected")
	secret := filepath.Join(t.TempDir(), "secret.jsonl")
	write(secret, "kernel secret")
	linked := os.Symlink(secret, filepath.Join(src, "link.jsonl")) == nil

	n, err := copyTraceFiles(src, dst, "worker", "1234abcd-ef56-7890")
	if err != nil {
		t.Fatalf("copy: %v", err)
	}
	if n != 1 {
		t.Fatalf("copied %d files, want 1", n)
	}
	want := filepath.Join(dst, "agent-worker-1234abcd-worker-20261203T110000Z-42.jsonl")
	body, err := os.ReadFile(want)
	if err != nil {
		t.Fatalf("collected file: %v", err)
	}
	if !strings.Contains(string(body), `"chat"`) {
		t.Fatalf("collected body %q", body)
	}
	entries, _ := os.ReadDir(dst)
	if len(entries) != 1 {
		t.Fatalf("trace dir holds %d files, want 1 (links=%v)", len(entries), linked)
	}

	// A second collection under the same name never overwrites the first.
	write(filepath.Join(src, "agent-worker-20261203T110000Z-42.jsonl"), "replaced")
	if n, err := copyTraceFiles(src, dst, "worker", "1234abcd-ef56-7890"); n != 0 || err == nil {
		t.Fatalf("second copy: n=%d err=%v, want 0 and an error", n, err)
	}
	if body, _ := os.ReadFile(want); !strings.Contains(string(body), `"chat"`) {
		t.Fatalf("the first file was overwritten: %q", body)
	}
}

// No trace folder is no trace, and no error; a sandbox with the trace off
// collects nothing.
func TestCollectTraces_MissingOrOff(t *testing.T) {
	if n, err := copyTraceFiles(filepath.Join(t.TempDir(), "none"), t.TempDir(), "a", "i"); n != 0 || err != nil {
		t.Fatalf("missing folder: n=%d err=%v", n, err)
	}
	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, AgentTraceDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, AgentTraceDir, "x.jsonl"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := NewAgentSandbox(AgentSandboxOptions{}).collectTraces("a", "i", work); n != 0 {
		t.Fatalf("trace off: collected %d", n)
	}
	var nilSB *AgentSandbox
	if n := nilSB.collectTraces("a", "i", work); n != 0 {
		t.Fatalf("nil sandbox: collected %d", n)
	}
	dst := filepath.Join(t.TempDir(), "traces")
	if n := NewAgentSandbox(AgentSandboxOptions{TraceDir: dst}).collectTraces("a", "i", work); n != 1 {
		t.Fatalf("trace on: collected %d, want 1", n)
	}
}

func TestTraceFileName_SafeAndPrefixed(t *testing.T) {
	got := traceFileName(`bad/agent:id`, "abcdef12-3456", `..\evil name.jsonl`)
	if strings.ContainsAny(got, `/\: `) || !strings.HasPrefix(got, "agent-") || !strings.HasSuffix(got, ".jsonl") {
		t.Fatalf("traceFileName = %q", got)
	}
}

// ENG-3497 end to end through the real launch path (GetOrBootInstance →
// sandbox.StartCmd → eviction → cleanup): the kernel sets CAMBRIAN_TRACE_DIR to
// its own run-trace directory for every agent (AgentEnvExtras); under the
// sandbox the instance sees its scratch trace/ folder instead, writes its trace
// there, and when it exits the file is in the kernel's directory under a
// kernel-chosen agent-* name, and the scratch is gone.
func TestE2E_SandboxedTraceCollectedIntoKernelTraceDir(t *testing.T) {
	if testing.Short() {
		t.Skip("launches a real subprocess; skipped in -short")
	}
	root := e2eRoot(t)
	workRoot := filepath.Join(root, "w")
	kernelTrace := filepath.Join(root, "kernel-out", "traces")
	sb := NewAgentSandbox(AgentSandboxOptions{WorkRoot: workRoot, KernelDir: filepath.Join(root, "kernel"), TraceDir: kernelTrace})
	im := NewInstanceManager("127.0.0.1:1")
	im.SetAgentContainment(AgentContainment{Sandbox: sb})
	im.SetAgentTransport(AgentTransport{KernelSocket: listenKernelSocketForTest})
	im.SetEnvExtras([]string{"AGENTMGR_CHAOS_HELPER=probe", AgentTraceEnv + "=" + kernelTrace})
	exe := probeExe(t, root)
	def := &domain.AgentDefinition{ID: "probe", Runtime: domain.RuntimeBinary, ExecPath: exe,
		Dir: filepath.Dir(exe), TrustTier: "first-party"}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	inst, err := im.GetOrBootInstance(ctx, def, "")
	if err != nil {
		t.Fatalf("boot: %v", err)
	}
	if err := waitHealthy(ctx, inst.SocketPath, 10*time.Second); err != nil {
		t.Fatalf("probe not serving: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(inst.SocketPath), "probe.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rep probeReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Trace == "" || withinPath(rep.Trace, kernelTrace) || !withinPath(rep.Trace, workRoot) {
		t.Fatalf("the sandboxed agent's %s = %q; want its scratch trace/ folder under %s", AgentTraceEnv, rep.Trace, workRoot)
	}
	im.mu.Lock()
	pe := im.exits[inst.ID]
	im.mu.Unlock()
	im.EvictInstance(inst.ID)
	select {
	case <-pe.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the evicted agent did not exit")
	}
	files, _ := filepath.Glob(filepath.Join(kernelTrace, "agent-probe-"+shortInstance(inst.ID)+"-*.jsonl"))
	if len(files) != 1 {
		all, _ := os.ReadDir(kernelTrace)
		t.Fatalf("collected trace files = %v (dir holds %v)", files, all)
	}
	if body, _ := os.ReadFile(files[0]); !strings.Contains(string(body), "probe span") {
		t.Fatalf("collected trace body %q", body)
	}
	if m, _ := filepath.Glob(filepath.Join(workRoot, "first-party", "probe-*")); len(m) != 0 {
		t.Fatalf("scratch survived the exit: %v", m)
	}
}
