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
