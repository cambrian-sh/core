package network

import (
	"context"
	"path/filepath"
	"testing"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/storage"
)

// scratchWritingAgent stands in for an agent whose tool call offloaded a large
// result: during CallAgent it writes what ToolExecutor's ledger-off path writes
// (a "tool_result" node), plus a durable node that must survive.
type scratchWritingAgent struct {
	fakeAuctioneer
	store            domain.ContentStore
	scratch, durable domain.CID
	t                *testing.T
}

func (a *scratchWritingAgent) CallAgent(ctx context.Context, agentID string, h *domain.Handoff, ex string) (*domain.Handoff, error) {
	var err error
	if a.scratch, err = a.store.Put(ctx, []byte(`{"rows":"a large tool result"}`), domain.NodeTypeToolResult, nil, "rows"); err != nil {
		a.t.Fatalf("put tool_result: %v", err)
	}
	if a.durable, err = a.store.Put(ctx, []byte("an evidence body"), "evidence", nil, "evidence"); err != nil {
		a.t.Fatalf("put evidence: %v", err)
	}
	return a.fakeAuctioneer.CallAgent(ctx, agentID, h, ex)
}

func scratchLaneServer(store domain.ContentStore, agent domain.StepDispatcher) *Server {
	return &Server{
		Dispatcher:   agent,
		ContentStore: store,
		ExecCfg: config.ExecutionConfig{
			Lane: config.LaneConfig{
				Default:     config.LaneSingleAgent,
				SingleAgent: config.SingleAgentLaneConfig{AgentID: "react_baseline_agent"},
			},
		},
	}
}

// ENG-2688: with the run ledger off, a single-agent request's offloaded tool
// results are collected when the request ends, through the production content
// store, and durable nodes are kept.
func TestExecute_SingleAgentLane_LedgerOffCollectsToolResultScratch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, err := storage.NewBBoltContentStore(filepath.Join(dir, "cs.db"), filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatalf("open content store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	agent := &scratchWritingAgent{
		fakeAuctioneer: fakeAuctioneer{resp: &domain.Handoff{Payload: &domain.Payload{Data: []byte("answer")}}},
		store:          store,
		t:              t,
	}
	s := scratchLaneServer(store, agent)
	if _, err := s.Execute(context.Background(), &pb.Handoff{Payload: &pb.Object{Type: "task", Data: []byte("look it up")}}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	ctx := context.Background()
	if has, _ := store.Has(ctx, agent.scratch); has {
		t.Fatal("the request's tool_result scratch is still in the content store after the request ended")
	}
	if has, _ := store.Has(ctx, agent.durable); !has {
		t.Fatal("a durable node was evicted with the request's scratch")
	}
}

// A store that does not track plans falls back to GC with nothing kept.
type gcCountingStore struct {
	domain.ContentStore
	gcCalls int
	keep    []domain.CID
}

func (g *gcCountingStore) GC(_ context.Context, keep []domain.CID) error {
	g.gcCalls++
	g.keep = keep
	return nil
}

func TestBeginLaneScratch_UntrackedStoreFallsBackToGC(t *testing.T) {
	t.Parallel()
	g := &gcCountingStore{}
	s := &Server{ContentStore: g}
	s.beginLaneScratch(context.Background())()
	if g.gcCalls != 1 || len(g.keep) != 0 {
		t.Fatalf("GC calls = %d keep = %v, want one GC keeping nothing", g.gcCalls, g.keep)
	}
}

func TestBeginLaneScratch_NoStoreIsANoOp(t *testing.T) {
	t.Parallel()
	(&Server{}).beginLaneScratch(context.Background())()
}
