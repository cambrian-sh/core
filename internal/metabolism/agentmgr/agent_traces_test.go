package agentmgr

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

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

// writeTraceFile writes (or appends to) a file, creating its folder.
func writeTraceFile(t *testing.T, p, body string, appendTo bool) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if appendTo {
		flags = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	}
	f, err := os.OpenFile(p, flags, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(body); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func readTraceFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// The kernel copies only regular top-level *.jsonl files, names them itself
// (agent-<agent>-<instance>-…), and never writes into a file already there.
func TestTraceCopier_RegularJSONLOnlyUnderKernelNames(t *testing.T) {
	work, dst := t.TempDir(), t.TempDir()
	src := filepath.Join(work, AgentTraceDir)
	const chat = "{\"name\":\"chat\"}\n"
	writeTraceFile(t, filepath.Join(src, "agent-worker-20261203T110000Z-42.jsonl"), chat, false)
	writeTraceFile(t, filepath.Join(src, "notes.txt"), "not a trace", false)
	writeTraceFile(t, filepath.Join(src, "sub", "deep.jsonl"), "nested: not collected", false)
	secret := filepath.Join(t.TempDir(), "secret.jsonl")
	writeTraceFile(t, secret, "kernel secret", false)
	linked := os.Symlink(secret, filepath.Join(src, "link.jsonl")) == nil

	n, err := newTraceCopier(dst, 0).finish("worker", "1234abcd-ef56-7890", work)
	if err != nil || n != 1 {
		t.Fatalf("copy: n=%d err=%v, want 1 file", n, err)
	}
	want := filepath.Join(dst, "agent-worker-1234abcd-worker-20261203T110000Z-42.jsonl")
	if got := readTraceFile(t, want); got != chat {
		t.Fatalf("collected body %q", got)
	}
	if entries, _ := os.ReadDir(dst); len(entries) != 1 {
		t.Fatalf("trace dir holds %d files, want 1 (links=%v)", len(entries), linked)
	}

	// Another copier (a second kernel, a replayed exit) finds the name taken:
	// it is refused, the first file untouched.
	writeTraceFile(t, filepath.Join(src, "agent-worker-20261203T110000Z-42.jsonl"), "replaced\n", false)
	if n, err := newTraceCopier(dst, 0).finish("worker", "1234abcd-ef56-7890", work); n != 0 || err == nil {
		t.Fatalf("second copy: n=%d err=%v, want 0 and an error", n, err)
	}
	if got := readTraceFile(t, want); got != chat {
		t.Fatalf("the first file was written into: %q", got)
	}
}

// ENG-3500: while the instance runs, each copy appends the complete new lines
// only; at exit the rest, an unfinished last line included; after that the
// instance is forgotten.
func TestTraceCopier_LiveLinesThenTheRestAtExit(t *testing.T) {
	work, dst := t.TempDir(), t.TempDir()
	src := filepath.Join(work, AgentTraceDir, "agent-w-1.jsonl")
	got := filepath.Join(dst, traceFileName("w", "inst-0001", "agent-w-1.jsonl"))
	c := newTraceCopier(dst, time.Hour)
	c.watch("w", "inst-0001", work)

	c.copyLive() // no folder yet: nothing, no error
	if b := readTraceFile(t, got); b != "" {
		t.Fatalf("copied before anything was written: %q", b)
	}
	writeTraceFile(t, src, "{\"a\":1}\n{\"b\":", false)
	c.copyLive()
	if b := readTraceFile(t, got); b != "{\"a\":1}\n" {
		t.Fatalf("after the first copy: %q; want the complete line only", b)
	}
	writeTraceFile(t, src, "2}\n{\"c\":3}\n", true)
	c.copyLive()
	c.copyLive() // nothing new: nothing appended
	if b := readTraceFile(t, got); b != "{\"a\":1}\n{\"b\":2}\n{\"c\":3}\n" {
		t.Fatalf("after the second copy: %q", b)
	}
	writeTraceFile(t, src, "{\"d\"", true)
	if n, err := c.finish("w", "inst-0001", work); n != 1 || err != nil {
		t.Fatalf("exit copy: n=%d err=%v", n, err)
	}
	const all = "{\"a\":1}\n{\"b\":2}\n{\"c\":3}\n{\"d\""
	if b := readTraceFile(t, got); b != all {
		t.Fatalf("after the exit copy: %q", b)
	}
	// Forgotten after its exit: the live copy no longer reads it.
	writeTraceFile(t, src, "\n", true)
	c.copyLive()
	if b := readTraceFile(t, got); b != all {
		t.Fatalf("the instance was copied again after its exit: %q", b)
	}
}

// The copy loop is one goroutine the caller owns: it copies on its interval
// and ends on Stop (and on its context), leaking nothing.
func TestTraceCopier_StartStopNoLeak(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	work, dst := t.TempDir(), t.TempDir()
	sb := NewAgentSandbox(AgentSandboxOptions{WorkRoot: t.TempDir(), TraceDir: dst, TraceCopyInterval: 10 * time.Millisecond})
	sb.watchTraces("w", "inst-0002", work)
	done := make(chan error, 1)
	go func() { done <- sb.RunTraceCopy(context.Background()) }()
	writeTraceFile(t, filepath.Join(work, AgentTraceDir, "x.jsonl"), "{}\n", false)
	target := filepath.Join(dst, traceFileName("w", "inst-0002", "x.jsonl"))
	deadline := time.Now().Add(5 * time.Second)
	for readTraceFile(t, target) == "" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if readTraceFile(t, target) != "{}\n" {
		t.Fatal("the running copy did not copy the line")
	}
	sb.StopTraceCopy()
	sb.StopTraceCopy() // twice is fine
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunTraceCopy did not return after StopTraceCopy")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := NewAgentSandbox(AgentSandboxOptions{TraceDir: dst}).RunTraceCopy(ctx); err != nil {
		t.Fatal(err)
	}
	if err := NewAgentSandbox(AgentSandboxOptions{}).RunTraceCopy(context.Background()); err != nil {
		t.Fatal("trace off: RunTraceCopy must return at once")
	}
}

// No trace folder is no trace, and no error; a sandbox with the trace off
// collects nothing.
func TestCollectTraces_MissingOrOff(t *testing.T) {
	if n, err := newTraceCopier(t.TempDir(), 0).finish("a", "i", filepath.Join(t.TempDir(), "none")); n != 0 || err != nil {
		t.Fatalf("missing folder: n=%d err=%v", n, err)
	}
	work := t.TempDir()
	writeTraceFile(t, filepath.Join(work, AgentTraceDir, "x.jsonl"), "{}", false)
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
	// The agent sees its scratch at the path the sandbox shows it: the host
	// path on Windows, the bubblewrap mount (/tmp/work) on Linux
	// (CAMBR-DF190). Its TEMP is <scratch>/tmp, so the trace folder must be
	// <scratch>/trace as the agent sees it, never the kernel's directory.
	// That the file reaches the kernel's directory is checked below.
	if want := filepath.Join(filepath.Dir(rep.Temp), AgentTraceDir); rep.Trace == "" || rep.Trace != want ||
		withinPath(rep.Trace, kernelTrace) {
		t.Fatalf("the sandboxed agent's %s = %q; want its scratch trace/ folder %q (TEMP %q)", AgentTraceEnv, rep.Trace, want, rep.Temp)
	}
	if m, _ := filepath.Glob(filepath.Join(workRoot, "first-party", "probe-*", AgentTraceDir)); len(m) != 1 {
		t.Fatalf("the agent's scratch trace/ folder on the host, under %s: %v", workRoot, m)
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
