package network

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/llm"
	"google.golang.org/protobuf/proto"
)

// ENG-3423 (ADR-0195 D8 item 3): an agent run recorded with execution.llm.replay
// mode record replays exactly with mode replay. The agent's native turns go the
// production path: the agent-plane GenerateWithTools RPC -> the gateway (lease,
// meter) -> the real llm.Provider with the record/replay layer -> the real Anthropic
// adapter. In replay the endpoint is never called, the agent gets the same turns
// (text, tool calls with their provider ids, usage), and a turn the recording does
// not hold is refused with the divergence named.

func replayGateway(t *testing.T, endpoint string, rc config.LLMReplayConfig) (*Server, domain.LeaseID) {
	t.Helper()
	rr, err := llm.NewRecordReplay(rc.Active(), rc.Dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	provider, err := llm.NewProvider(config.LLMProviderConfig{
		Default: "claude",
		Generators: []config.GeneratorConfig{{ID: "claude", Provider: "anthropic", Model: "claude-haiku-5-5",
			Endpoint: endpoint + "/v1", TimeoutMs: 5000, NativeTools: true}},
	}, nil, llm.WithRecordReplay(rr))
	if err != nil {
		t.Fatal(err)
	}
	meter := llm.NewSpendMeter(0, nil, nil)
	gw := NewLLMGateway(config.ExecutionConfig{
		Session: config.SessionConfig{SessionTokenTTLMultiplier: 5},
		LLM:     config.LLMConfig{LLMGatewayMaxConcurrency: 4, Replay: rc},
	}, meter)
	gw.SetStepModels(provider)
	lease, err := gw.Acquire(context.Background(),
		domain.StepAllocation{Winner: domain.AgentDefinition{ID: "llm:claude"}}, 1<<20, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	gw.BindLease(lease, domain.LeaseBinding{SessionID: "s-replay", StepIndex: 0, AgentID: "study-designer"})
	return &Server{LLMGateway: gw, SpendMeter: meter}, lease
}

// runStudyTurns drives two agent turns; the second carries the first turn's tool
// call and its result, as the SDK loop does, so it can only match the recording
// when the first turn replayed the same provider call id.
func runStudyTurns(t *testing.T, s *Server, lease domain.LeaseID) []*pb.GenerateWithToolsResponse {
	t.Helper()
	ctx := ctxWithMD("x-agent-id", "study-designer")
	msgs := []*pb.ModelMessageProto{{Role: "user", Content: "Is scrap on line three higher with worn tools?"}}
	var out []*pb.GenerateWithToolsResponse
	for i := 0; i < 2; i++ {
		resp, err := s.GenerateWithTools(ctx, &pb.GenerateWithToolsRequest{
			LeaseId: string(lease), System: agentSystem, Messages: msgs, Tools: agentTools,
		})
		if err != nil {
			t.Fatalf("turn %d: %v", i+1, err)
		}
		out = append(out, resp)
		msgs = append(msgs, &pb.ModelMessageProto{Role: "assistant", ToolCalls: resp.GetToolCalls()})
		for _, c := range resp.GetToolCalls() {
			msgs = append(msgs, &pb.ModelMessageProto{Role: "tool", ToolCallId: c.GetId(), Content: `{"invoices":[]}`})
		}
	}
	return out
}

func TestReplayE2E_ARecordedAgentRunReplaysExactlyWithoutTheModel(t *testing.T) {
	t.Parallel()
	api := &cachingMessagesAPI{}
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	t.Cleanup(srv.Close)
	dir := t.TempDir()

	rec, lease := replayGateway(t, srv.URL, config.LLMReplayConfig{Mode: "record", Dir: dir})
	recorded := runStudyTurns(t, rec, lease)
	if len(api.bodies) != 2 {
		t.Fatalf("recording run reached the model %d times, want 2", len(api.bodies))
	}

	var hits atomic.Int32
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(dead.Close)
	rep, lease2 := replayGateway(t, dead.URL, config.LLMReplayConfig{Mode: "replay", Dir: dir})
	replayed := runStudyTurns(t, rep, lease2)

	for i := range recorded {
		if !proto.Equal(recorded[i], replayed[i]) {
			t.Errorf("turn %d differs:\nrecorded %v\nreplayed %v", i+1, recorded[i], replayed[i])
		}
	}
	if hits.Load() != 0 {
		t.Errorf("the replayed run reached the model %d time(s)", hits.Load())
	}

	// A turn the recorded run never made is refused, and the error names where it
	// diverged; nothing reaches the model.
	ctx := ctxWithMD("x-agent-id", "study-designer")
	_, err := rep.GenerateWithTools(ctx, &pb.GenerateWithToolsRequest{
		LeaseId: string(lease2), System: agentSystem, Tools: agentTools,
		Messages: []*pb.ModelMessageProto{{Role: "user", Content: "Is scrap on line four higher with worn tools?"}},
	})
	if err == nil || !strings.Contains(err.Error(), "no recorded output") || !strings.Contains(err.Error(), "differs at message 0 (user)") {
		t.Errorf("divergent turn: %v", err)
	}
	if hits.Load() != 0 {
		t.Error("a divergent replayed turn reached the model")
	}
}
