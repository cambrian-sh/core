package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/llmusage"
	"github.com/cambrian-sh/core/internal/memory"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// QueryMemory handles the QueryMemory RPC: delegates to the MemorySearcher (which
// owns embedding, ACL filtering, and vector search) and translates results to proto.
func (s *Server) QueryMemory(ctx context.Context, req *pb.MemoryRequest) (*pb.MemoryResponse, error) {
	// ADR-0134 D4 (contract 0099): the event-time parameters. Checked first, so an
	// inverted window or one this kernel cannot apply is refused before any work.
	tq, err := eventTimeQueryOf(req.GetReferenceTime(), req.GetEventAfter(), req.GetEventBefore())
	if err != nil {
		return nil, err
	}
	ctx = domain.WithEventTimeQuery(ctx, tq)

	callerID := ""
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("x-agent-id"); len(vals) > 0 {
			callerID = vals[0]
		}
	}
	// ADR-0034 (D13): the session ID lets the MemorySearcher look up the
	// non-forgeable caller_scope from the session record server-side.
	//
	// Phase 0: it is RESOLVED from the caller's opaque BudgetLease rather than read
	// straight off the header. The header used to carry the lease (agents) or a session
	// ID (operator) interchangeably, so this lookup was handed a lease, missed, and fell
	// through to agent-only scope — Phase-2 caller-scope enforcement never engaged. See
	// resolveCallerSession.
	sessionID := s.resolveCallerSession(ctx)
	if sessionID != "" {
		ctx = domain.WithSessionID(ctx, sessionID)
	}
	// ADR-0085 D7: a recorded surface OVERRIDES the transport-derived one. It is
	// the narrower, more specific fact — a conversation opened on an outsider
	// ingress stays an outsider conversation even when a later turn arrives over
	// an internal path. Widening on the way in is exactly the escalation the clamp
	// exists to prevent.
	//
	// Resolved for EVERY caller, not only those with a session. A chat turn has no
	// session — its lease carries a conversation instead — so gating this on
	// sessionID left every turn from a Telegram user authorised as a plain agent
	// call, with the policy linked to `surface:chat:telegram` never consulted and
	// no decision ever attributed to the entry point.
	ctx = s.withTurnSurface(ctx, sessionID)

	// The conversation this recall is for: its owner's read predicate narrows the
	// agent's (T-20261106-conversations-cannot-be-opened-as-a-given). Resolved from
	// the lease, like the session above.
	ctx = s.withConversationOwner(ctx)

	// The query is a person's text: INFO carries its length and fingerprint only;
	// the raw text is DEBUG (T-20261103-kernel-logs-print-raw-query-text-and-leaf).
	slog.InfoContext(ctx, "QueryMemory called", append([]any{"caller", callerID}, memory.TextLogAttrs("query", req.GetQuery())...)...)
	slog.DebugContext(ctx, "QueryMemory query text", "caller", callerID, "query", req.GetQuery())

	// The agentic control row is a loop artifact, not a memory: its Text is the
	// LLM-SYNTHESIZED answer and its metadata carries the whole hop trace. Shipping
	// it as an ordinary ranked hit (Score 2.0, position 0) handed every agent a
	// fabricated "memory" to ground on and inflated every hit count. It reaches
	// only callers that opt in via the x-agentic-control metadata header (the
	// benchmark harness does, to read the typed status + trace); every other caller
	// gets retrieved evidence only. The opt-in rides the context into the agentic
	// loop so the closing synthesis LLM call — whose only output is that row — runs
	// only for callers that will see it
	// (T-20261102-agentic-synthesis-llm-call-is-computed-for). The operator plane
	// opts in separately (QueryService.answer).
	wantControl := false
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("x-agentic-control"); len(vals) > 0 && vals[0] != "" {
			wantControl = true
		}
	}
	if wantControl {
		ctx = memory.WithAgenticSynthesis(ctx)
	}

	// ADR-0098: an agent searching memory is the single most common reason a turn takes
	// time. Reporting it is the difference between a status line that moves and one that
	// reads as a hang.
	s.reportProgress(ctx, domain.PhaseSearching)
	// A recall (an agentic retrieval chain can run for minutes on its own lease) is
	// activity on the CALLER's lease while it runs, for the plan idle watchdog and
	// the chat stall watchdog. callerLease drops a lease the caller does not hold.
	defer s.trackLeaseWork(callerLease(ctx, s.LLMGateway))()

	// The kernel's own LLM calls for this recall (the agentic retrieval chain's
	// retrieval_agent stream, any memory organ) go back as the "cambrian-llm-usage"
	// trailer, counted by the ADR-0131 SpendMeter (llmusage.Trailer). Deferred, so a
	// failed recall still reports what it spent.
	ctx, sendLLMUsage := llmusage.WithTally(ctx)
	defer sendLLMUsage()

	if s.MemorySearcher == nil {
		return &pb.MemoryResponse{Results: []*pb.MemoryResult{}}, nil
	}

	// x-lane="procedures" is the ADR-0094 D5 lane; anything else is the default
	// fact lane ("what do I know"). Removed lanes fall to the fact lane, as an old
	// client that still sends them expects an answer: "scenes" and "precedents"
	// (2026-11-05, decisions/scenes-cancelled.md) and "actions" (ENG-1645 — the
	// ADR-0049 D4 action records it read are no longer written since ENG-1595; the
	// SDK's recall_actions now returns [] without calling the kernel).
	var results []domain.SearchResult
	lane := ""
	if md, ok := metadata.FromIncomingContext(ctx); ok && len(md.Get("x-lane")) > 0 {
		lane = md.Get("x-lane")[0]
	}
	// ENGINE-REQ-45 (CAMBR-DF203): an optional stage that fails (rerank, graph
	// expansion) is skipped and the recall still answers; the report carries the
	// skip into the recall's ledger entry below.
	ctx, stages := domain.WithRetrievalStageReport(ctx)
	switch lane {
	case "procedures":
		// ADR-0094 D5: stored routines ("how has this gone here?").
		results, err = s.MemorySearcher.SearchProcedures(ctx, req.GetQuery(), callerID)
	default:
		results, err = s.MemorySearcher.Search(ctx, req.GetQuery(), callerID)
	}
	if err != nil {
		// ENGINE-REQ-2 (CAMBR-DF77): a read the decision point refused is an
		// access error to the agent, not an empty answer.
		if errors.Is(err, domain.ErrReadNotAuthorized) {
			// ENGINE-REQ-1 (CAMBR-DF317): the refusal is in the run ledger too.
			s.recordRecallRefusal(ctx, callerID, req.GetQuery(), err)
			return nil, status.Error(codes.PermissionDenied, err.Error())
		}
		return nil, fmt.Errorf("querymemory: %w", err)
	}

	// Defence in depth: without the opt-in the loop no longer builds the row, but
	// any path that still produces one must not hand it to an ordinary caller.
	if !wantControl {
		kept := make([]domain.SearchResult, 0, len(results))
		for _, r := range results {
			if r.Document.ID == memory.AgenticControlID {
				continue
			}
			kept = append(kept, r)
		}
		results = kept
	}

	// Step-2 observability (diagnostic, zero behavior change): emit an AgentStepEvent so
	// the harness can measure query-thrash (how many/how similar an agent's queries are)
	// and context poisoning from retrieval provenance — SelfHits are results the caller
	// itself authored (self-referential feedback), CrossSessionHits are results written in
	// another session bleeding in. Only for agent callers (callerID set).
	if s.EventBus != nil && callerID != "" {
		self, cross := 0, 0
		for _, r := range results {
			if r.Document.Metadata == nil {
				continue
			}
			if r.Document.Metadata["source_agent"] == callerID {
				self++
			}
			if sid := domain.DocSessionID(r.Document.Metadata); sid != "" && domain.SessionID(sid) != sessionID {
				cross++
			}
		}
		_ = s.EventBus.Publish(ctx, domain.AgentStepEvent{
			SessionID:        string(sessionID),
			AgentID:          callerID,
			Action:           "memory_query",
			Query:            req.GetQuery(),
			Hits:             len(results),
			SelfHits:         self,
			CrossSessionHits: cross,
		})
	}

	// ADR-0145 D1/D8: the recall is a ledger entry of the caller's turn or step, so
	// what a reply or a step answer states from memory can be cited and checked
	// (recall_ledger.go; T-20261109-chat-agent-answers-a-published-rule).
	recallRef := s.recordRecall(ctx, callerID, req.GetQuery(), results, stages.SkippedStages())

	// ENG-531: every recalled record is content the caller's session consumed,
	// labelled with its source class (domain.RecordSourceClass, from the
	// kernel-stamped provenance) and reported to the Rule-of-Two gate under the
	// caller's taint scope. Reported for the whole window, before the top-k trim
	// below: the agentic chain read them all.
	classes := s.observeRecall(s.withTaintScope(ctx, callerLeaseID(ctx, nil)), results)

	pbResults := make([]*pb.MemoryResult, 0, len(results))
	for i, r := range results {
		// ADR-0048 A1 (D10): fold the provenance/freshness facts the SDK renders into
		// the metadata payload. source_agent + session_id (D9) are already in Metadata
		// (kernel-stamped at write, ADR-0048 D1); the TEMPORAL facts (created_at,
		// last_accessed, activation) live on the Document STRUCT, not in Metadata, so
		// without this they never reach the agent. Reserved underscore keys avoid any
		// collision with real metadata keys. A rendering fact, not value-routing
		// (Zero-Hardcode-clean — the agent's LLM decides whether a stale fact warrants
		// re-verification; this never gates routing).
		meta := make(map[string]any, len(r.Document.Metadata)+3)
		maps.Copy(meta, r.Document.Metadata)
		meta["_activation_strength"] = r.Document.ActivationStrength
		// Kernel-stamped, overwriting any stored key of the same name.
		meta[domain.MetaSourceClass] = string(classes[i])
		// Where the fact comes from, for the agent to name in its reply (the source
		// document and its section), and the recall's ledger entry to cite.
		if doc, sec := recallSource(r.Document); doc != "" || sec != "" {
			if doc != "" {
				meta["_source_document"] = doc
			}
			if sec != "" {
				meta["_section_path"] = sec
			}
		}
		if recallRef != "" && r.Document.ID != domain.SubstrateCitationsID {
			meta["_ledger_ref"] = recallRef
		}
		if !r.Document.CreatedAt.IsZero() {
			meta["_created_at"] = r.Document.CreatedAt.UTC().Format(time.RFC3339)
		}
		if !r.Document.LastAccessedAt.IsZero() {
			meta["_last_accessed_at"] = r.Document.LastAccessedAt.UTC().Format(time.RFC3339)
		}
		metaJSON, err := json.Marshal(meta)
		if err != nil {
			metaJSON = []byte("{}")
		}
		// ADR-0048 #1: represent a fact by its one-line Summary when present (the
		// agent reads the gist, not the full body); the full content is reachable via
		// metadata["content_cid"] (carried in metaJSON) through get_context_node.
		text := r.Document.Text
		if r.Document.Summary != "" {
			text = r.Document.Summary
		}
		ht := domain.HitEventTime(r.Document)
		pbResults = append(pbResults, &pb.MemoryResult{
			Text:          text,
			Score:         float32(r.Score),
			Metadata:      string(metaJSON),
			EventTime:     pbTime(ht.EventTime),
			EventTimeEnd:  pbTime(ht.EventTimeEnd),
			TimeSource:    string(ht.Source),
			TimePrecision: string(ht.Precision),
		})
	}

	// Honor the caller's requested window. The MemorySearcher returns the
	// server-side recall window (config recall_top_k); results are already
	// blend-ranked best-first, so the prefix IS the top-k. This only ever
	// returns FEWER (never fabricates), and k==0 (unset) keeps the full window
	// — without this, req.TopK was silently dropped and every caller got the
	// config window regardless of what it asked for.
	if k := int(req.GetTopK()); k > 0 && len(pbResults) > k {
		trimmed := pbResults[:k:k]
		// ADR-0118 D5: the synthetic substrate-citations row is out-of-band
		// metadata appended AFTER the ranked window, not a ranked hit —
		// truncating it away would silently delete the citation the answer
		// arrived with. results and pbResults are index-aligned by the
		// mapping loop above.
		for i := k; i < len(results); i++ {
			if results[i].Document.ID == domain.SubstrateCitationsID {
				trimmed = append(trimmed, pbResults[i])
			}
		}
		pbResults = trimmed
	}

	return &pb.MemoryResponse{Results: pbResults, PolicyNote: s.policyNote(ctx, callerID, len(pbResults))}, nil
}

// policyNote explains an EMPTY result set that access policy caused, so an agent
// can say "I am not permitted to see that" instead of "I found nothing" (ADR-0085
// INV-3). It returns "" when results were returned, when no decision point is
// installed, or when policy played no part — annotating every response would
// train callers to ignore the field.
//
// It re-asks the decision point rather than threading the earlier decision back
// out of the search path: the question is cheap (a cache hit on the resolver) and
// keeping it out of the retrieval signatures is worth more than saving it.
func (s *Server) policyNote(ctx context.Context, callerID string, resultCount int) string {
	if resultCount > 0 || s.Authz == nil {
		return ""
	}
	// The same surface the recall was decided on (the D7 re-stamp above), so the
	// note explains the decision that was actually made.
	pred, dec := s.Authz.ReadFilter(ctx, domain.AgentPrincipal(callerID),
		domain.SurfaceFromContextOr(ctx, domain.SurfaceRef{Kind: domain.SurfaceAgent}))
	switch {
	case pred == nil:
		// The principal did not resolve at all — the single most silent failure in
		// the system, now stated out loud.
		return dec.Explain()
	case dec.Reason == domain.ReasonUnsatisfiablePolicy:
		return dec.Explain()
	case !pred.Bypass && len(pred.PartyScopedTags) > 0 && len(pred.PartyIdentities) == 0:
		// Party-scoped with NOBODY resolved. This is the misconfiguration case
		// (ADR-0121 D6) and it is worth its own sentence, because the number zero
		// is the whole diagnosis: the reader is not "party to nothing", the
		// deployment could not say who they are, and those need different fixes.
		// Without this it reads as an ordinary boundary and someone goes looking
		// at the policy instead of at the resolver.
		return "no party identities resolved for this principal, so every record scoped to " +
			strings.Join(pred.PartyScopedTags, ", ") + " is refused; " + dec.Explain()
	case !pred.Bypass && len(pred.PartyScopedTags) > 0:
		// Party-scoped and the reader DOES have identities — so this is the
		// entitlement working, and saying so distinguishes it from a tag denial.
		return "you are a party to none of the records that match; " + dec.Explain()
	case !pred.Bypass && !pred.IsZero():
		// A real predicate applied and nothing came back. That may be an honest
		// "no data", but the caller deserves to know a boundary was in play.
		return "no results within the caller's access boundary; " + dec.Explain()
	default:
		return "" // unrestricted read, genuinely empty corpus
	}
}

// eventTimeQueryOf converts and checks the wire event-time query (ADR-0134 D4)
// through domain.EventTimeQuery.Validate, the one check both planes share: an
// inverted or empty window is INVALID_ARGUMENT. The window is applied in SQL beside
// the read scope (ADR-0134 P2).
func eventTimeQueryOf(ref, after, before *timestamppb.Timestamp) (domain.EventTimeQuery, error) {
	var q domain.EventTimeQuery
	for _, f := range []struct {
		name string
		ts   *timestamppb.Timestamp
		dst  *time.Time
	}{{"reference_time", ref, &q.ReferenceTime}, {"event_after", after, &q.EventAfter}, {"event_before", before, &q.EventBefore}} {
		t, err := wireTime(f.name, f.ts)
		if err != nil {
			return domain.EventTimeQuery{}, err
		}
		if t != nil {
			*f.dst = *t
		}
	}
	if err := q.Validate(); err != nil {
		return domain.EventTimeQuery{}, status.Error(codes.InvalidArgument, err.Error())
	}
	return q, nil
}

// pbTime converts a time for the wire; the zero time is "unset".
func pbTime(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t.UTC())
}
