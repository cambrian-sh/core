package domain

import (
	"context"
	"testing"
)

type countingRefusals struct{ n int }

func (c *countingRefusals) ObserveOperatorRefusal(context.Context, OperatorRefusal) { c.n++ }

// The fan-out hands one refusal to each observer and skips a nil one, so the
// role gate stays a single call (ADR-2108).
func TestMultiOperatorRefusalObserver_FansOutAndSkipsNil(t *testing.T) {
	a, b := &countingRefusals{}, &countingRefusals{}
	MultiOperatorRefusalObserver{a, nil, b}.ObserveOperatorRefusal(context.Background(), OperatorRefusal{Method: "/m"})
	if a.n != 1 || b.n != 1 {
		t.Fatalf("a heard %d, b heard %d; want 1 each", a.n, b.n)
	}
}
