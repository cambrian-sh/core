package mcp

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/cambrian-sh/core/domain"
)

// ENG-812 (owner decision 2026-11-24): every MCP tool call carries an
// idempotency key, and a call that was sent and got no answer is recorded as
// "outcome unknown" instead of being retried blindly. End to end: the one
// ToolExecutor, the real MCP handler, an in-process MCP server over the SDK's
// transport, and the durable idempotency cache over the action record.

// slowServer serves "post" (blocks until the caller gives up while block is
// set), "read" (answers at once) and records each call's action key.
type slowServer struct {
	mu    sync.Mutex
	block bool
	calls map[string]int
	keys  []any
}

func (s *slowServer) record(tool string, req *mcpsdk.CallToolRequest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls == nil {
		s.calls = map[string]int{}
	}
	s.calls[tool]++
	s.keys = append(s.keys, req.Params.Meta[domain.ActionKeyMetaKey])
	return s.block
}

// key returns the action key of the i-th call. It reads under the lock: the
// server goroutine appends to keys in record (CAMBR-DF189).
func (s *slowServer) key(i int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, _ := s.keys[i].(string)
	return k
}

func (s *slowServer) count(tool string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[tool]
}

func (s *slowServer) connect(t *testing.T) *mcpsdk.ClientSession {
	t.Helper()
	ctx := context.Background()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "erp", Version: "1.0.0"}, nil)
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "post", Description: "post"},
		func(c context.Context, req *mcpsdk.CallToolRequest, in echoIn) (*mcpsdk.CallToolResult, echoOut, error) {
			if s.record("post", req) {
				<-c.Done() // the write may land on the far side; no answer comes back
				return nil, echoOut{}, c.Err()
			}
			return nil, echoOut{Echo: in.Value}, nil
		})
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "read", Description: "read"},
		func(_ context.Context, req *mcpsdk.CallToolRequest, in echoIn) (*mcpsdk.CallToolResult, echoOut, error) {
			s.record("read", req)
			return nil, echoOut{Echo: in.Value}, nil
		})
	clientT, serverT := mcpsdk.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	sess, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "cambrian", Version: "1.0.0"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func TestMCPHandler_TimeoutIsOutcomeUnknownAndAnRPCErrorIsNot(t *testing.T) {
	t.Parallel()
	s := &slowServer{block: true}
	h := &Handler{Sessions: staticSource{"erp": s.connect(t)}, CallTimeout: 50 * time.Millisecond}
	_, err := h.Execute(context.Background(), domain.ToolCall{ToolName: "mcp:erp/post", ArgsJSON: []byte(`{"value":"x"}`)})
	var unknown *domain.OutcomeUnknownError
	if !errors.As(err, &unknown) || !errors.Is(err, domain.ErrOutcomeUnknown) || !strings.HasPrefix(err.Error(), domain.OutcomeUnknownPrefix) {
		t.Fatalf("a timed-out call: %v; want outcome unknown", err)
	}
	// The server answered (no such tool): the outcome is known.
	_, err = h.Execute(context.Background(), domain.ToolCall{ToolName: "mcp:erp/nope", ArgsJSON: []byte(`{}`)})
	if err == nil || errors.Is(err, domain.ErrOutcomeUnknown) {
		t.Fatalf("a JSON-RPC error: %v; want a known failure", err)
	}
}

func TestMCP_EveryCallKeyedAndATimedOutWriteIsNotRunAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := &slowServer{block: true}
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "mcp:erp/post", Effects: []domain.ToolEffect{domain.EffectWrite}})
	reg.Register(domain.SystemTool{Name: "mcp:erp/read", Effects: []domain.ToolEffect{domain.EffectRead}})
	records := domain.NewMemActionRecordStore()
	exec := newTestToolExecutor(t, domain.ToolExecutorControls{Registry: reg, Unrestricted: true,
		Idempotency: domain.NewDurableIdempotencyCache(time.Hour, records)},
		domain.ToolExecutor{MCPHandler: &Handler{Sessions: staticSource{"erp": s.connect(t)}, CallTimeout: 50 * time.Millisecond},
			InlineThreshold: 1 << 20})
	step := domain.WithStepCall(ctx, domain.StepCall{RunID: "run-812", StepIndex: 1})
	args := []byte(`{"value":"invoice-7"}`)
	key := domain.IdempotencyKey("run-812", 1, "mcp:erp/post", args)

	// A read outside any plan step still carries a key: one per dispatch.
	for i := 0; i < 2; i++ {
		if r := exec.Execute(ctx, domain.ToolCallRequest{AgentID: "a", ToolName: "mcp:erp/read", ArgsJSON: args}); r.Error != "" || r.Denied {
			t.Fatalf("read: %+v", r)
		}
	}
	k1, k2 := s.key(0), s.key(1)
	if !strings.HasPrefix(k1, "call:") || !strings.HasPrefix(k2, "call:") || k1 == k2 {
		t.Fatalf("read keys %q %q: want two distinct per-dispatch keys", k1, k2)
	}

	// The write times out: outcome unknown, recorded ambiguous with that text.
	first := exec.Execute(step, domain.ToolCallRequest{AgentID: "a", ToolName: "mcp:erp/post", ArgsJSON: args})
	if !first.OutcomeUnknown || !strings.HasPrefix(first.Error, domain.OutcomeUnknownPrefix) {
		t.Fatalf("timed-out write: %+v", first)
	}
	if got := s.key(2); got != key {
		t.Fatalf("the write's key %q, want its action key %q", got, key)
	}
	rec, err := records.Get(ctx, key)
	if err != nil || rec.State != domain.ActionStateAmbiguous || !strings.HasPrefix(rec.Error, domain.OutcomeUnknownPrefix) {
		t.Fatalf("record: %+v %v", rec, err)
	}

	// The retry of the same step is answered "outcome unknown"; nothing is sent.
	s.mu.Lock()
	s.block = false
	s.mu.Unlock()
	again := exec.Execute(step, domain.ToolCallRequest{AgentID: "a", ToolName: "mcp:erp/post", ArgsJSON: args})
	if !again.OutcomeUnknown || !strings.Contains(again.Error, "not sent again") || s.count("post") != 1 {
		t.Fatalf("retry: %+v, server saw %d posts", again, s.count("post"))
	}
	// After a restart (a fresh cache over the same record) it still is not sent.
	exec2 := newTestToolExecutor(t, domain.ToolExecutorControls{Registry: reg, Unrestricted: true,
		Idempotency: domain.NewDurableIdempotencyCache(time.Hour, records)},
		domain.ToolExecutor{MCPHandler: &Handler{Sessions: staticSource{"erp": s.connect(t)}}, InlineThreshold: 1 << 20})
	after := exec2.Execute(step, domain.ToolCallRequest{AgentID: "a", ToolName: "mcp:erp/post", ArgsJSON: args})
	if !after.OutcomeUnknown || s.count("post") != 1 {
		t.Fatalf("after restart: %+v, server saw %d posts", after, s.count("post"))
	}
	if rec, _ := records.Get(ctx, key); rec.State != domain.ActionStateAmbiguous {
		t.Fatalf("the record moved to %s", rec.State)
	}
	// A different write (other arguments) runs normally.
	other := exec2.Execute(step, domain.ToolCallRequest{AgentID: "a", ToolName: "mcp:erp/post", ArgsJSON: []byte(`{"value":"invoice-8"}`)})
	if other.Error != "" || other.OutcomeUnknown || s.count("post") != 2 {
		t.Fatalf("another write: %+v", other)
	}
}
