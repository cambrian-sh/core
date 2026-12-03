package app

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/kernel"
	"github.com/cambrian-sh/core/internal/metabolism/agentmgr"
)

// ENG-3497 end to end: a REAL Python agent using the SDK's own run-trace writer
// (cambrian_agent_sdk.run_trace) runs under the agent sandbox, launched through
// the real path (GetOrBootInstance → startSandboxed → sandbox.StartCmd), with
// the environment the kernel sets on every agent (kernel.AgentEnvExtras with
// execution.trace on, which names the kernel's own run-trace directory).
//
// Asserted:
//   - the agent opens its trace writer (live runs 26 and 27 logged
//     run_trace_open_failed: the sandbox hides the kernel's directory) and
//     writes its span into its scratch trace/ folder, not the kernel's dir;
//   - once the instance is evicted, the span is in the kernel's run-trace
//     directory in an agent-* file the kernel named.
//
// Needs the kernel-managed env's interpreter with the SDK (KERNEL_ONLY_E2E_PY,
// as the AppContainer e2e; python-env status prints it).
func TestE2E_SandboxedSDKAgentTraceReachesKernelTraceDir(t *testing.T) {
	py := os.Getenv("KERNEL_ONLY_E2E_PY")
	if py == "" {
		t.Skip("set KERNEL_ONLY_E2E_PY to the kernel-managed env's interpreter (python-env status) to run the sandboxed run-trace e2e")
	}
	rec := &recordingHealth{}
	srv := grpc.NewServer()
	healthpb.RegisterHealthServer(srv, rec)
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sockets := newAgentSocketServer()
	sockets.start(srv)
	go func() { _ = srv.Serve(tcp) }()
	defer func() {
		srv.Stop()
		sockets.stop()
	}()

	root, err := os.MkdirTemp("", "trce")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	code := filepath.Join(root, "code")
	kernelDir := filepath.Join(root, "kernel")
	kernelTrace := filepath.Join(root, "kernel-out", "traces")
	for _, d := range []string{code, filepath.Join(kernelDir, "configs"), kernelTrace} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(code, "trace_probe.py"), []byte(traceProbePy), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Execution.Trace.Enabled = true
	cfg.Execution.Trace.Dir = kernelTrace
	workRoot := filepath.Join(root, "w")
	sb := agentmgr.NewAgentSandbox(agentmgr.AgentSandboxOptions{
		WorkRoot:         workRoot,
		KernelDir:        kernelDir,
		KernelStatePaths: []string{filepath.Join(kernelDir, "configs")},
		FirstPartyRefuse: true,
		TraceDir:         kernelTrace,
	})
	im := instanceManagerWithPython(t, agentmgr.NewInstanceManager(tcp.Addr().String()), py)
	im.SetAgentContainment(agentmgr.AgentContainment{Sandbox: sb})
	im.SetAgentTransport(agentmgr.AgentTransport{KernelSocket: sockets.Open})
	im.SetAgentBootTimeout(60 * time.Second)
	im.SetEnvExtras(kernel.AgentEnvExtras(cfg))

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	def := &domain.AgentDefinition{ID: "trace_probe", Runtime: domain.RuntimePython, ExecPath: "trace_probe.py",
		Dir: code, TrustTier: "first-party"}
	inst, err := im.GetOrBootInstance(ctx, def, "")
	if err != nil {
		t.Fatalf("boot: %v", err)
	}
	evicted := false
	defer func() {
		if !evicted {
			im.EvictInstance(inst.ID)
		}
	}()
	got := rec.waitFor(ctx, "trace_probe;")
	if got == "" {
		t.Fatalf("no report from the probe over the kernel connection; seen %v", rec.all())
	}
	t.Logf("report: %s", got)
	if !strings.Contains(got, ";writer=open") {
		t.Fatalf("the sandboxed agent could not open its run trace: %s", got)
	}
	if strings.Contains(got, "dir="+kernelTrace+";") || !strings.Contains(got, string(filepath.Separator)+"trace;") {
		t.Fatalf("the sandboxed agent traced to %s; want its scratch trace folder", got)
	}

	im.EvictInstance(inst.ID)
	evicted = true
	pattern := filepath.Join(kernelTrace, "agent-trace_probe-*.jsonl")
	deadline := time.Now().Add(30 * time.Second)
	var files []string
	for time.Now().Before(deadline) {
		if files, _ = filepath.Glob(pattern); len(files) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(files) != 1 {
		all, _ := os.ReadDir(kernelTrace)
		t.Fatalf("agent trace files in the kernel's directory = %v (it holds %v)", files, all)
	}
	body, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"probe span"`) || !strings.Contains(string(body), `"agent-trace_probe"`) {
		t.Fatalf("collected trace body: %s", body)
	}
}

// traceProbePy serves the agent socket (so the boot completes), writes one span
// through the SDK's run-trace writer, and reports over the kernel connection
// whether the writer opened and where it writes.
const traceProbePy = `
import os, sys, time
from concurrent import futures
import grpc
from cambrian_agent_sdk.channel import build_channel
from cambrian_agent_sdk import run_trace

def arg(name):
    a = sys.argv
    return a[a.index(name) + 1] if name in a else ""

sock, addr = arg("--socket"), arg("--substrate-addr")
server = grpc.server(futures.ThreadPoolExecutor(max_workers=1))
server.add_insecure_port("unix:" + sock)
server.start()

w = run_trace.writer("trace_probe")
state = "none"
if w is not None:
    w.span("probe span", {"gen_ai.operation.name": "chat"})
    state = "open"
report = "trace_probe;writer=%s;dir=%s;" % (state, os.environ.get("CAMBRIAN_TRACE_DIR", ""))
raw = report.encode()
def varint(n):
    out = b""
    while True:
        b, n = n & 0x7F, n >> 7
        out += bytes([b | (0x80 if n else 0)])
        if not n:
            return out
req = b"\x0a" + varint(len(raw)) + raw  # HealthCheckRequest{service: report}
check = build_channel(addr).unary_unary("/grpc.health.v1.Health/Check",
    request_serializer=lambda b: b, response_deserializer=lambda b: b)
for _ in range(50):
    try:
        check(req, timeout=3)
        break
    except grpc.RpcError as e:
        print("kernel not reached yet:", e.code(), flush=True)
        time.sleep(0.2)
time.sleep(600)
`
