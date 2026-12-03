package domain

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fixedCheck struct {
	name    string
	refusal string
	err     error
}

func (c fixedCheck) Name() string { return c.name }

func (c fixedCheck) CheckFinalAnswer(context.Context, FinalAnswer) (FinalAnswerVerdict, error) {
	return FinalAnswerVerdict{Refusal: c.refusal}, c.err
}

func TestFinalAnswerChecks(t *testing.T) {
	ctx := context.Background()
	if v, err := (FinalAnswerChecks{}).CheckFinalAnswer(ctx, FinalAnswer{Text: "x"}); err != nil || v.Refused() {
		t.Fatalf("the empty list accepts: %+v %v", v, err)
	}
	cs := FinalAnswerChecks{fixedCheck{name: "a"}, fixedCheck{name: "b", refusal: "do B"}, fixedCheck{name: "c", err: errors.New("boom")}}
	v, err := cs.CheckFinalAnswer(ctx, FinalAnswer{Text: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if !v.Refused() || v.Check != "b+c" || !strings.Contains(v.Refusal, "do B") || !strings.Contains(v.Refusal, "boom") {
		t.Fatalf("every refusal joined, a check error refuses: %+v", v)
	}
	if cs.Name() != "a+b+c" {
		t.Fatalf("name = %q", cs.Name())
	}
}

type composingCheck struct{ name, answer string }

func (c composingCheck) Name() string { return c.name }

func (c composingCheck) CheckFinalAnswer(context.Context, FinalAnswer) (FinalAnswerVerdict, error) {
	return FinalAnswerVerdict{Answer: c.answer}, nil
}

// ADR-0195 D6: accepting checks may compose the answer; the list joins their
// compositions in order, and a refusal drops them.
func TestFinalAnswerChecks_ComposedAnswer(t *testing.T) {
	ctx := context.Background()
	cs := FinalAnswerChecks{fixedCheck{name: "a"}, composingCheck{name: "b", answer: "first"}, composingCheck{name: "c", answer: " second "}}
	v, err := cs.CheckFinalAnswer(ctx, FinalAnswer{Text: "agent text"})
	if err != nil || v.Refused() || v.Answer != "first\n\nsecond" {
		t.Fatalf("composed = %+v %v", v, err)
	}
	refused := append(cs, fixedCheck{name: "d", refusal: "do D"})
	if v, _ := refused.CheckFinalAnswer(ctx, FinalAnswer{Text: "x"}); !v.Refused() || v.Answer != "" {
		t.Fatalf("a refusal carries no composed answer: %+v", v)
	}
	if v, _ := (FinalAnswerChecks{fixedCheck{name: "a"}}).CheckFinalAnswer(ctx, FinalAnswer{Text: "x"}); v.Answer != "" {
		t.Fatalf("no composition keeps the agent's text: %+v", v)
	}
}
