package domain

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Final-answer checks (owner directive 2026-11-29, decision draft
// decisions/an-answerable-question-never-ends-without-a-study.md; ENG-3236).
//
// A final-answer check is platform code that decides whether an agent's final
// answer may end a run. The single-agent lane asks every registered check
// after the lane's agent returns its answer (network.Server.executeSingleAgent)
// and before the answer reaches the caller. A refusal goes back to the agent,
// which keeps working on the same lease and session; an answer still refused
// after the configured rounds never reaches the caller as an answer.
//
// The port names nothing a plugin owns: a plugin contributes a check through
// app.Registry.AddFinalAnswerCheck, and the composition root hands the lane
// the checks as a required constructor argument (AGENTS.md §2.3), so a lane
// without its checks cannot be built. A check decides a closing, so it fails
// closed: an error is a refusal.

// The lane's keys for a refused answer.
const (
	// ExitReasonAnswerRefused is the HandoffKeyExitReason of a run whose final
	// answer a check still refused after the last round: the response carries
	// the refusal, never the refused answer, and is partial and resumable.
	ExitReasonAnswerRefused = "answer_refused"
	// HandoffKeyAnswerRefused names the check(s) that refused, on that response.
	HandoffKeyAnswerRefused = "_answer_refused"
	// HandoffKeyAnswerCheckRound is the round number on a retry's handoff (1 for
	// the first retry).
	HandoffKeyAnswerCheckRound = "_answer_check_round"
	// HandoffKeyAnswerClaims is the agent result's context key that carries the
	// claims its final answer makes, as JSON (ENG-3274; the SDK's final_answer
	// claims). The kernel carries them to the checks raw and never interprets
	// them: what a claim type means is the checking plugin's.
	HandoffKeyAnswerClaims = "_answer_claims"
)

// FinalAnswer is what a check sees: the answer text and the kernel's own facts
// about the run that produced it (never the agent's claims about them).
type FinalAnswer struct {
	// SessionID is the task session the run belongs to; the agent's tool calls
	// carried it (SessionIDFromContext).
	SessionID SessionID
	// RunID is the lane's run.
	RunID RunID
	// LeaseID is the run's lease (session token); the agent's tool calls
	// resolved it (ResolvedLeaseFromContext). Empty without a gateway.
	LeaseID LeaseID
	// ConversationID is the conversation the run belongs to: the chat turn's,
	// or the conversation an Execute session is linked to (ADR-0084 D2).
	// Empty when none. With SessionID it is the run's lineage (ENG-3244).
	ConversationID string
	// AgentID is the agent that answered.
	AgentID string
	// Text is the final answer as the agent returned it.
	Text string
	// Claims are the claims the answer declares, raw as the agent's result
	// carried them (HandoffKeyAnswerClaims); nil when it declared none. The
	// agent's own statement: a check verifies it, never trusts it.
	Claims json.RawMessage
	// Origin, Request and ActingFor are the run's request (ENG-3271,
	// request_intake.go): who ordered it, its text, and whom the run acts for.
	Origin    RequestOrigin
	Request   string
	ActingFor string
}

// AnswerClaims is the raw claims a response carries (HandoffKeyAnswerClaims),
// nil when none.
func AnswerClaims(resp *Handoff) json.RawMessage {
	if resp == nil {
		return nil
	}
	if c := strings.TrimSpace(resp.Context[HandoffKeyAnswerClaims]); c != "" {
		return json.RawMessage(c)
	}
	return nil
}

// FinalAnswerVerdict is a check's answer. The zero value accepts.
type FinalAnswerVerdict struct {
	// Refusal is "" to accept. Otherwise it is addressed to the agent and says
	// what it must do next, not only which rule the answer broke.
	Refusal string
	// Check names the check that refused (logs, the response metadata).
	Check string
	// Answer, on an accepting verdict, is the answer the caller receives in
	// place of the agent's text: the check composed it itself, for example
	// from the answer's structured claims and the platform's own records
	// (ADR-0195 D6), so no sentence of it is the agent's. "" keeps the agent's
	// text. Ignored on a refusal. The kernel delivers it without reading it.
	Answer string
}

// HandoffKeyAnswerComposed marks a response whose answer a final-answer check
// composed (FinalAnswerVerdict.Answer): "true". The agent's own text is not
// delivered.
const HandoffKeyAnswerComposed = "_answer_composed"

// Refused reports whether the answer was refused.
func (v FinalAnswerVerdict) Refused() bool { return strings.TrimSpace(v.Refusal) != "" }

// FinalAnswerCheck is the port a final-answer check implements.
type FinalAnswerCheck interface {
	// Name names the check (logs, the response metadata, the refusal's source).
	Name() string
	// CheckFinalAnswer accepts or refuses one final answer. An error refuses it
	// (FinalAnswerChecks.CheckFinalAnswer): a check that cannot read its facts
	// cannot let the answer close anything.
	CheckFinalAnswer(ctx context.Context, a FinalAnswer) (FinalAnswerVerdict, error)
}

// FinalAnswerChecks runs every check in order and joins their refusals: an
// answer must pass all of them. The empty list accepts every answer and is the
// OSS kernel's explicit default (no plugin registered a check).
type FinalAnswerChecks []FinalAnswerCheck

// Name implements FinalAnswerCheck.
func (cs FinalAnswerChecks) Name() string {
	names := make([]string, 0, len(cs))
	for _, c := range cs {
		names = append(names, c.Name())
	}
	return strings.Join(names, "+")
}

// CheckFinalAnswer implements FinalAnswerCheck. Every check runs, so the agent
// is told every reason in one refusal. A check's error is turned into a
// refusal naming it, never skipped (fail closed).
func (cs FinalAnswerChecks) CheckFinalAnswer(ctx context.Context, a FinalAnswer) (FinalAnswerVerdict, error) {
	var refusals, names, composed []string
	for _, c := range cs {
		if c == nil {
			continue
		}
		v, err := c.CheckFinalAnswer(ctx, a)
		if err != nil {
			v = FinalAnswerVerdict{Refusal: fmt.Sprintf("the platform could not check this answer (%s: %v), so it cannot end the run yet; "+
				"give your final answer again once more of your work is recorded", c.Name(), err)}
		}
		if v.Refused() {
			refusals = append(refusals, strings.TrimSpace(v.Refusal))
			names = append(names, c.Name())
		} else if s := strings.TrimSpace(v.Answer); s != "" {
			composed = append(composed, s)
		}
	}
	if len(refusals) == 0 {
		// Composed answers of several accepting checks are joined in check
		// order; with none the agent's text stands.
		return FinalAnswerVerdict{Answer: strings.Join(composed, "\n\n")}, nil
	}
	return FinalAnswerVerdict{Refusal: strings.Join(refusals, "\n\n"), Check: strings.Join(names, "+")}, nil
}
