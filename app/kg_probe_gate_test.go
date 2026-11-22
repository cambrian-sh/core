package app

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/memory"
	"github.com/cambrian-sh/core/internal/pyenv"
)

// envGatedCaller stands in for the agent transport: like the launch gate, it
// refuses to start the kg_extractor agent while the sandbox Python env builds,
// and answers the empty probe batch once it is ready.
type envGatedCaller struct {
	env   pythonEnvGate
	calls atomic.Int64
}

func (c *envGatedCaller) CallAgent(_ context.Context, agentID string, _ *domain.Handoff, _ string) (*domain.Handoff, error) {
	c.calls.Add(1)
	if _, err := c.env.Interpreter(); err != nil {
		return nil, err
	}
	return &domain.Handoff{FromAgent: agentID, Payload: &domain.Payload{Data: []byte(`{"triplets": []}`)}}, nil
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// ENG-2658 through the boot wiring: the real batcher, the real kg_extractor
// dispatcher and the gate boot_tools installs (kgProbeGate). On a first boot
// the kernel serves, the env is still building: the probe waits and starts no
// agent. When the env is built the probe runs once and logs READY.
func TestKgProbe_FirstBootProbesOnceThePythonEnvIsReady(t *testing.T) {
	out := &syncBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelInfo})))
	defer slog.SetDefault(prev)

	env := newDelayedPythonEnv(pyenv.Interpreter{})
	serving := newServingSignal()
	caller := &envGatedCaller{env: env}
	b := memory.NewChunkTripletsBatcher(nil, nil, memory.ChunkTripletsBatcherConfig{LLMTimeout: 5 * time.Second})
	b.UseExtractor(kgExtractorDispatcherFrom(config.IngestionConfig{KgExtractorCallAttempts: 1}, caller))
	b.UseProbeGate(kgProbeGate(serving.C(), env))
	b.Start(context.Background())
	defer b.Stop()

	serving.markServing()
	time.Sleep(100 * time.Millisecond)
	if n := caller.calls.Load(); n != 0 {
		t.Fatalf("the probe called the agent %d times while the env was building", n)
	}
	env.finish()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "KG extractor READY") {
		if time.Now().After(deadline) {
			t.Fatalf("no READY after the env was built: %q", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if strings.Contains(out.String(), "NOT READY") || caller.calls.Load() != 1 {
		t.Fatalf("calls = %d, log %q", caller.calls.Load(), out.String())
	}
}

// A build that fails settles the gate: the probe runs, and its WARN names the
// cause instead of waiting forever.
func TestKgProbe_FailedEnvBuildSettlesTheGateAndWarns(t *testing.T) {
	out := &syncBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelInfo})))
	defer slog.SetDefault(prev)

	env := newDelayedPythonEnv(pyenv.Interpreter{})
	serving := newServingSignal()
	serving.markServing()
	caller := &envGatedCaller{env: env}
	b := memory.NewChunkTripletsBatcher(nil, nil, memory.ChunkTripletsBatcherConfig{LLMTimeout: 5 * time.Second})
	b.UseExtractor(kgExtractorDispatcherFrom(config.IngestionConfig{KgExtractorCallAttempts: 1}, caller))
	b.UseProbeGate(kgProbeGate(serving.C(), env))
	b.Start(context.Background())
	defer b.Stop()

	env.fail(errorString("disk full"))
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "KG extractor NOT READY") {
		if time.Now().After(deadline) {
			t.Fatalf("no NOT READY after the build failed: %q", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "disk full") {
		t.Fatalf("the WARN lacks the cause: %q", out.String())
	}
}

type errorString string

func (e errorString) Error() string { return string(e) }
