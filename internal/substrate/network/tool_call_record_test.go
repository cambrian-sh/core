package network

import (
	"context"
	"errors"
	"strings"
	"testing"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
)

type factsRecorder struct {
	err  error
	seen []domain.ToolCallFacts
}

func (r *factsRecorder) Name() string { return "holds" }
func (r *factsRecorder) RecordToolCall(_ context.Context, f domain.ToolCallFacts) error {
	r.seen = append(r.seen, f)
	return r.err
}

// ENG-3244: every attempted call reaches the recorders before the executor,
// with its raw arguments and lineage, even one the policy then denies; a
// recording failure refuses the call and says so, never as a denial.
func TestExecuteTool_RecordsEveryAttemptedCall(t *testing.T) {
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "design_study"})
	grants := domain.NewInMemoryGrantsStore() // no grant: the executor denies the call
	rec := &factsRecorder{}
	srv := &Server{toolCalls: domain.ToolCallRecorders{rec}, ToolExecutor: &domain.ToolExecutor{Registry: reg, Grants: grants,
		Handler: staticToolHandler{result: []byte(`{}`)}}}
	args := `{"case":"case:investigation:00ff","formulation":{"ref":"question:ab@1"}}`
	resp, err := srv.ExecuteTool(ctxWithAgentID("agent-a"), &pb.ExecuteToolRequest{ToolName: "design_study", ArgsJson: args, LeaseId: "lease-9"})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Denied {
		t.Fatalf("the call must still be denied by policy: %+v", resp)
	}
	if len(rec.seen) != 1 || string(rec.seen[0].Args) != args || rec.seen[0].Tool != "design_study" ||
		rec.seen[0].LeaseID != "lease-9" || rec.seen[0].AgentID != "agent-a" {
		t.Fatalf("recorded facts: %+v", rec.seen)
	}

	grants.Set("agent-a", []domain.ToolGrant{{Tool: "design_study", Policy: domain.ToolResourcePolicy{AllowAll: true}}})
	rec.err = errors.New("db down")
	resp, err = srv.ExecuteTool(ctxWithAgentID("agent-a"), &pb.ExecuteToolRequest{ToolName: "design_study", ArgsJson: args, LeaseId: "lease-9"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Denied || !strings.Contains(resp.Error, "recording failure, not a denial") || !strings.Contains(resp.Error, "db down") {
		t.Fatalf("a recording failure must refuse the call as such: %+v", resp)
	}
}
