package operator

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
)

// UnknownToolCallSource lists and resolves tool calls whose outcome is unknown
// (ENG-2822; domain.UnknownToolCalls over the durable action record).
type UnknownToolCallSource interface {
	List(ctx context.Context, limit int) ([]domain.DurableAction, error)
	Resolve(ctx context.Context, key, action, reason string) (domain.DurableAction, error)
}

const (
	unknownToolCallsDefault = 100
	unknownToolCallsMax     = 1000
)

// ListUnknownToolCalls lists the tool calls whose outcome is unknown (contract
// 0121, capability "unknown-tool-calls"): identifiers, state and error — never
// the arguments, only their hash.
func (s *Service) ListUnknownToolCalls(ctx context.Context, req *pb.ListUnknownToolCallsOpRequest) (*pb.ListUnknownToolCallsOpResponse, error) {
	if s.unknownToolCalls == nil {
		return nil, status.Error(codes.Unimplemented, "this kernel keeps no durable action record")
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = unknownToolCallsDefault
	}
	if limit > unknownToolCallsMax {
		limit = unknownToolCallsMax
	}
	recs, err := s.unknownToolCalls.List(ctx, limit)
	if err != nil {
		if errors.Is(err, domain.ErrUnknownCallsOff) {
			return nil, status.Error(codes.Unimplemented, err.Error())
		}
		return nil, status.Errorf(codes.Unavailable, "unknown tool calls: %v", err)
	}
	resp := &pb.ListUnknownToolCallsOpResponse{}
	for _, r := range recs {
		op := &pb.UnknownToolCallOp{
			Key: r.Key, Tool: r.Tool, RunId: string(r.RunID), StepIndex: int32(r.StepIndex),
			Principal: r.Principal, SessionId: string(r.SessionID), ArgsHash: r.ArgsHash,
			State: string(r.State), Error: r.Error,
		}
		if !r.CreatedAt.IsZero() {
			op.CreatedAtUnixMs = r.CreatedAt.UnixMilli()
		}
		if !r.UpdatedAt.IsZero() {
			op.UpdatedAtUnixMs = r.UpdatedAt.UnixMilli()
		}
		resp.Calls = append(resp.Calls, op)
	}
	return resp, nil
}

// ResolveUnknownToolCall settles one unknown-outcome call on a person's word
// (contract 0121): "took_effect", "no_effect" or "retry". Mutating: command_id
// + reason, audited; the reason is also kept on the action record.
func (s *Service) ResolveUnknownToolCall(ctx context.Context, req *pb.ResolveUnknownToolCallOpRequest) (*pb.CommandAck, error) {
	if s.unknownToolCalls == nil {
		return nil, status.Error(codes.Unimplemented, "this kernel keeps no durable action record")
	}
	if req.GetKey() == "" {
		return nil, status.Error(codes.InvalidArgument, "key is required")
	}
	action := req.GetAction()
	switch action {
	case domain.ActionResolveTookEffect, domain.ActionResolveNoEffect, domain.ActionResolveRetry:
	default:
		return nil, status.Errorf(codes.InvalidArgument, "action must be %q, %q or %q",
			domain.ActionResolveTookEffect, domain.ActionResolveNoEffect, domain.ActionResolveRetry)
	}
	return s.runMutation(ctx, req.GetCommandId(), req.GetReason(),
		"resolve_unknown_tool_call", "action_record", req.GetKey(), action,
		func() error {
			_, err := s.unknownToolCalls.Resolve(ctx, req.GetKey(), action, req.GetReason())
			switch {
			case err == nil:
				return nil
			case errors.Is(err, domain.ErrActionRecordNotFound):
				return status.Error(codes.NotFound, err.Error())
			case errors.Is(err, domain.ErrActionOutcomeKnown), errors.Is(err, domain.ErrActionMaybeInFlight),
				errors.Is(err, domain.ErrActionTransition):
				return status.Error(codes.FailedPrecondition, err.Error())
			case errors.Is(err, domain.ErrUnknownCallsOff):
				return status.Error(codes.Unimplemented, err.Error())
			default:
				return status.Errorf(codes.Unavailable, "resolve: %v", err)
			}
		})
}
