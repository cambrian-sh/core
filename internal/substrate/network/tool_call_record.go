package network

import (
	"context"
	"encoding/json"

	"github.com/cambrian-sh/core/domain"
)

// recordToolCall hands an attempted call to the tool call recorders
// (domain.ToolCallRecorder, ENG-3244) before the executor decides anything,
// with the lineage the kernel resolved for the call. A refusal is returned as
// the call's error text, said as a recording failure so neither the agent nor
// its loop's repeated-denial stop mistakes it for a policy denial; "" when the
// call may proceed.
func (s *Server) recordToolCall(ctx context.Context, lease domain.LeaseID, agentID, tool, argsJSON string) string {
	if s.toolCalls == nil {
		return "" // only a Server literal a test builds; NewServer refuses nil
	}
	sid, _ := domain.SessionIDFromContext(ctx)
	f := domain.ToolCallFacts{Tool: tool, Args: json.RawMessage(argsJSON), AgentID: agentID, LeaseID: lease,
		SessionID: sid, ConversationID: domain.ConversationIDFromContext(ctx)}
	// ENG-3271: the request of the run the lease belongs to, from its binding,
	// and whom the run acts for.
	if b, known := s.resolveLeaseFor(ctx, lease); known && b.Origin != "" {
		f.Origin, f.RequestKind, f.Request = b.Origin, b.RequestKind, b.Request
		if s.RunPrincipal != nil {
			f.ActingFor = s.RunPrincipal(ctx, b)
		}
	}
	if err := s.toolCalls.RecordToolCall(ctx, f); err != nil {
		return "recording failure, not a denial: the platform could not record this call (" + err.Error() +
			"), so nothing was run; try the call again"
	}
	return ""
}

// conversationOfSession is the conversation a task session is linked to
// (ADR-0084 D2), "" when none or unknown.
func (s *Server) conversationOfSession(ctx context.Context, sid domain.SessionID) string {
	if sid == "" || s.SessionMgr == nil {
		return ""
	}
	ses, err := s.SessionMgr.GetSession(ctx, sid)
	if err != nil || ses == nil {
		return ""
	}
	return ses.ConversationID
}
