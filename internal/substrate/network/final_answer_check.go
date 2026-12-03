package network

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/cambrian-sh/core/domain"
)

// The single-agent lane's final-answer checks (ENG-3236; owner directive
// 2026-11-29, decisions/an-answerable-question-never-ends-without-a-study.md).
//
// The lane's agent loop runs in the agent process (the SDK); the kernel sees its
// final answer only when CallAgent returns. That is where the checks run: a
// refused answer is handed back to the same agent on the same lease and session
// with the refusal, the request and the refused draft — the chat reply check's
// enforced retry is the precedent (internal/chat/replyguard.go reviseReply) —
// and the agent keeps working. The rounds have no count of their own (owner,
// 2026-11-29: no new fixed limits; ENG-3240): they go on while the run's own
// budget lasts (its ceiling context: the caller's deadline less its reserve,
// execution.plan.plan_max_duration_ms, the idle watchdog) and stop as stuck
// when the agent hands back the same answer under the same refusal
// execution.lane.stuck.same_result_repeats times — the lane's existing
// no-progress threshold. An answer still refused then never reaches the caller
// as an answer: the response carries the refusal and is marked partial and
// resumable (exit_reason answer_refused).
//
// Rejected: a post_model hook. Its deny is a model-call error to the SDK, not a
// refusal the agent can act on, and it would judge every reply, not the run's
// answer. Rejected: a check inside the SDK loop alone — the SDK is the agent's
// runtime; the kernel keeps the final say. A partial result (a D4 cap) and a
// top-level ask-back are not final answers and are not checked.

// answerDraftRunes bounds the refused draft carried back to the agent.
const answerDraftRunes = 4000

// enforceFinalAnswer runs the final-answer checks over resp and returns the
// response the run ends with: the first accepted answer, or the refusal once
// the run's budget is spent or the agent is stuck. A dispatch error on a retry is returned as the run's
// error, like the first dispatch's.
func (s *Server) enforceFinalAnswer(ctx, callCtx context.Context, agentID string, handoff, resp *domain.Handoff,
	facts domain.FinalAnswer) (*domain.Handoff, error) {
	if s.answerCheck == nil {
		return resp, nil // only a Server literal a test builds; NewServer refuses nil
	}
	repeats := s.ExecCfg.Lane.SameResultRepeats()
	seen := map[string]int{}
	for round := 0; ; round++ {
		text, final := finalAnswerText(resp)
		if !final {
			return resp, nil
		}
		a := facts
		a.Text = text
		a.Claims = domain.AnswerClaims(resp) // ENG-3274: the answer's own claims, raw
		v, err := s.answerCheck.CheckFinalAnswer(callCtx, a)
		if err != nil {
			// FinalAnswerChecks turns a check's error into a refusal itself; an
			// error here is a check that is not that list. Fail closed.
			v = domain.FinalAnswerVerdict{Check: s.answerCheck.Name(),
				Refusal: fmt.Sprintf("the platform could not check this answer (%v), so it cannot end the run yet", err)}
		}
		if !v.Refused() {
			if round > 0 {
				slog.Info("single-agent lane: final answer accepted after the answer check's refusal", "run", facts.RunID,
					"agent", agentID, "rounds", round)
			}
			return composedAnswer(resp, v), nil
		}
		slog.Warn("single-agent lane: final answer refused", "event", "final_answer_refused", "run", facts.RunID,
			"session", facts.SessionID, "agent", agentID, "check", v.Check, "round", round)
		key := text + "\x00" + v.Refusal
		seen[key]++
		switch {
		case callCtx.Err() != nil:
			return refusedAnswer(resp, v, round, "the run's time budget is spent"), nil
		case repeats > 1 && seen[key] >= repeats:
			return refusedAnswer(resp, v, round, fmt.Sprintf("the agent gave the same answer under the same refusal %d times (execution.lane.stuck.same_result_repeats)", seen[key])), nil
		}
		next, err := s.Dispatcher.CallAgent(callCtx, agentID, answerRetryHandoff(handoff, text, v.Refusal, round+1), "")
		if err != nil {
			return nil, fmt.Errorf("answer check round %d: %w", round+1, err)
		}
		if next == nil {
			return nil, fmt.Errorf("answer check round %d: the agent returned no handoff", round+1)
		}
		if next.FromAgent == "" {
			next.FromAgent = agentID
		}
		if ctx.Err() != nil {
			return next, nil // the caller is gone or the run was cancelled; Execute reports it
		}
		resp = next
	}
}

// finalAnswerText returns the answer a response carries and whether it is a
// final answer at all: a D4 partial and a top-level ask-back are not.
func finalAnswerText(resp *domain.Handoff) (string, bool) {
	if resp.Payload == nil {
		return "", true
	}
	if resp.Payload.Type == domain.PayloadTypeInputRequired {
		return "", false
	}
	if strings.EqualFold(resp.Payload.Metadata[domain.AgentResultPartial], "true") {
		return "", false
	}
	return string(resp.Payload.Data), true
}

// answerRetryHandoff is the next round's request: the refusal first (what to do
// next), then the request the run is answering and the refused draft. The
// handoff context — lease, session token, lane caps, acting-for — is the run's
// own, so the agent's tool calls stay under the same session and lease.
func answerRetryHandoff(handoff *domain.Handoff, draft, refusal string, round int) *domain.Handoff {
	ctx := make(map[string]string, len(handoff.Context)+1)
	for k, v := range handoff.Context {
		ctx[k] = v
	}
	ctx[domain.HandoffKeyAnswerCheckRound] = strconv.Itoa(round)
	request := ""
	if handoff.Payload != nil {
		request = string(handoff.Payload.Data)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Your final answer was not accepted, so the run is still open (answer check %d).\n\n", round)
	b.WriteString(strings.TrimSpace(refusal))
	b.WriteString("\n\nThe request you are answering:\n")
	b.WriteString(strings.TrimSpace(request))
	if d := strings.TrimSpace(draft); d != "" {
		if r := []rune(d); len(r) > answerDraftRunes {
			d = string(r[:answerDraftRunes]) + " …"
		}
		b.WriteString("\n\nYour refused answer, for reference (do not repeat it as it is):\n")
		b.WriteString(d)
	}
	return &domain.Handoff{FromAgent: handoff.FromAgent, ToAgent: handoff.ToAgent, Context: ctx,
		Payload: &domain.Payload{Type: "task", Data: []byte(b.String())}}
}

// composedAnswer is the accepted response: the agent's own when no check
// composed the answer, else a copy carrying the composed text in its place
// (domain.FinalAnswerVerdict.Answer, ADR-0195 D6) and marked
// HandoffKeyAnswerComposed. The agent's text is not delivered.
func composedAnswer(resp *domain.Handoff, v domain.FinalAnswerVerdict) *domain.Handoff {
	text := strings.TrimSpace(v.Answer)
	if text == "" || resp == nil {
		return resp
	}
	ctx := make(map[string]string, len(resp.Context)+1)
	for k, val := range resp.Context {
		ctx[k] = val
	}
	ctx[domain.HandoffKeyAnswerComposed] = "true"
	payload := &domain.Payload{Type: "text"}
	if resp.Payload != nil {
		p := *resp.Payload
		payload = &p
	}
	payload.Data = []byte(text)
	return &domain.Handoff{FromAgent: resp.FromAgent, ToAgent: resp.ToAgent, Context: ctx, Payload: payload}
}

// refusedAnswer is the response of a run whose answer was still refused when
// the rounds ended (why): the refusal, never the refused answer, marked partial and
// resumable so the caller can continue the session.
func refusedAnswer(resp *domain.Handoff, v domain.FinalAnswerVerdict, rounds int, why string) *domain.Handoff {
	ctx := make(map[string]string, len(resp.Context)+1)
	for k, val := range resp.Context {
		ctx[k] = val
	}
	ctx[domain.HandoffKeyAnswerRefused] = v.Check
	text := fmt.Sprintf("The run ended without an accepted answer: the platform refused the agent's final answer "+
		"after %d answer check round(s): %s.\n\n%s", rounds, why, strings.TrimSpace(v.Refusal))
	return &domain.Handoff{FromAgent: resp.FromAgent, ToAgent: resp.ToAgent, Context: ctx,
		Payload: &domain.Payload{Type: "text", Data: []byte(text), Metadata: map[string]string{
			domain.AgentResultPartial: "true", domain.AgentResultExitReason: domain.ExitReasonAnswerRefused}}}
}
