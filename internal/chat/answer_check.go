package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/cambrian-sh/core/domain"
)

// The chat turn's final-answer checks (ENG-3238; owner directive 2026-11-29,
// decisions/an-answerable-question-never-ends-without-a-study.md: "never").
// The same domain.FinalAnswerCheck the single-agent lane runs on an Execute
// run's answer (network/final_answer_check.go) runs on a turn's reply: the
// chat agent holds the person's tools, investigation tools included, so a turn
// is a second way to close an investigation. A refused reply goes back to the
// agent on the same lease (its tool calls stay under the turn) with the
// refusal, the person's message and the refused draft — the reply check's
// enforced retry is the precedent (replyguard.go reviseReply), but this retry
// is a full turn with tools, because the fix is work (design a study), not a
// rewrite. The rounds have no count of their own: they go on while the turn's
// deadline lasts and stop as stuck when the same reply comes back under the
// same refusal Lane.Limits.SameResultRepeats times (the lane's existing
// threshold; with none set, only the deadline ends them). A reply still
// refused never reaches the person as an answer: they get the fixed sentence
// MsgAnswerRefused with what is still needed, stored as the turn's reply so
// the next turn continues from it.

// turnKeyAnswerCheckRound is the round number on a retry's handoff metadata.
const turnKeyAnswerCheckRound = domain.HandoffKeyAnswerCheckRound

// answerDraftRunes bounds the refused draft carried back to the agent.
const answerDraftRunes = 4000

// enforceAnswer returns the reply the turn ends with: the first one every
// check accepts, or the refusal statement.
func (s *TurnService) enforceAnswer(turnCtx context.Context, convID string, h *domain.Handoff, reply string,
	claims json.RawMessage, request string, lease domain.LeaseID, lang string) string {
	repeats := s.Lane.Limits.SameResultRepeats
	seen := map[string]int{}
	for round := 0; ; round++ {
		// ENG-3274: the reply's own claims (raw) and the turn's request: a chat
		// turn is its person's own request (ENG-3271).
		v, err := s.answerCheck.CheckFinalAnswer(turnCtx, domain.FinalAnswer{LeaseID: lease, ConversationID: convID, AgentID: s.leaseAgentID,
			Text: reply, Claims: claims, Origin: domain.RequestOriginCaller, Request: request})
		if err != nil {
			v = domain.FinalAnswerVerdict{Check: s.answerCheck.Name(),
				Refusal: fmt.Sprintf("the platform could not check this answer (%v), so it cannot end the turn yet", err)}
		}
		if !v.Refused() {
			if round > 0 {
				slog.Info("chat: reply accepted after the answer check's refusal", "conversation", convID, "rounds", round)
			}
			// A check may compose the reply itself (ADR-0195 D6): the person
			// gets the composed text, not the agent's.
			if composed := strings.TrimSpace(v.Answer); composed != "" {
				return composed
			}
			return reply
		}
		slog.Warn("chat: reply refused", "event", "final_answer_refused", "conversation", convID, "check", v.Check, "round", round)
		key := reply + "\x00" + v.Refusal
		seen[key]++
		if turnCtx.Err() != nil || (repeats > 1 && seen[key] >= repeats) {
			return refusedStatement(v, lang)
		}
		resp, err := s.pool.Dispatch(turnCtx, answerRetryTurn(h, reply, v.Refusal, round+1))
		if err != nil || resp == nil || resp.Payload == nil {
			slog.Warn("chat: the answer check's retry did not run", "conversation", convID, "err", err)
			return refusedStatement(v, lang)
		}
		claims = domain.AnswerClaims(resp)
		next := unwrapFinalAnswer(strings.TrimSpace(string(resp.Payload.Data)))
		if looksLikeControlEnvelope(next) {
			next = ""
		}
		reply = next
	}
}

// answerRetryTurn is the next round's handoff: the turn's own context (lease,
// conversation, lane keys) and metadata, with the refusal, the person's message
// and the refused draft as the message to work on.
func answerRetryTurn(h *domain.Handoff, draft, refusal string, round int) *domain.Handoff {
	md := make(map[string]string, len(h.Payload.Metadata)+1)
	for k, v := range h.Payload.Metadata {
		md[k] = v
	}
	md[turnKeyAnswerCheckRound] = strconv.Itoa(round)
	var b strings.Builder
	fmt.Fprintf(&b, "Your final answer was not accepted, so this turn is still open (answer check %d).\n\n", round)
	b.WriteString(strings.TrimSpace(refusal))
	b.WriteString("\n\nThe person's message you are answering:\n")
	b.WriteString(strings.TrimSpace(string(h.Payload.Data)))
	if d := strings.TrimSpace(draft); d != "" {
		if r := []rune(d); len(r) > answerDraftRunes {
			d = string(r[:answerDraftRunes]) + " …"
		}
		b.WriteString("\n\nYour refused answer, for reference (do not repeat it as it is):\n")
		b.WriteString(d)
	}
	return &domain.Handoff{FromAgent: h.FromAgent, ToAgent: h.ToAgent, Context: h.Context,
		Payload: &domain.Payload{Type: h.Payload.Type, Data: []byte(b.String()), Metadata: md}}
}

// refusedStatement is what the person sees when the reply is still refused.
func refusedStatement(v domain.FinalAnswerVerdict, lang string) string {
	return strings.ReplaceAll(Message(MsgAnswerRefused, lang), "{reason}", strings.TrimSpace(v.Refusal))
}
