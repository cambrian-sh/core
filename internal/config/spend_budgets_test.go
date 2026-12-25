package config

import (
	"strings"
	"testing"
)

// CAMBR-DF197 / ADR-2112: execution.llm.spend_budgets is checked at load.
func TestValidateSpendBudgets(t *testing.T) {
	ok := SpendBudgetConfig{Principal: "user:alice", Period: "day", LimitUSD: 1}
	// CAMBR-FT123: the kernel's own budget is accepted; its background work
	// pauses at the budget instead of being refused at load.
	kernel := SpendBudgetConfig{Principal: "system:kernel", Period: "day", LimitUSD: 1}
	if errs := validateSpendBudgets([]SpendBudgetConfig{ok, {Principal: "agent:planner", Period: "month", LimitUSD: 50}, kernel}); len(errs) != 0 {
		t.Fatalf("valid budgets refused: %v", errs)
	}
	cases := map[string]struct {
		b    []SpendBudgetConfig
		want string
	}{
		"no kind":    {[]SpendBudgetConfig{{Principal: "alice", Period: "day", LimitUSD: 1}}, "principal"},
		"empty id":   {[]SpendBudgetConfig{{Principal: "user:", Period: "day", LimitUSD: 1}}, "principal"},
		"week":       {[]SpendBudgetConfig{{Principal: "user:a", Period: "week", LimitUSD: 1}}, "period"},
		"zero limit": {[]SpendBudgetConfig{{Principal: "user:a", Period: "day"}}, "limit_usd"},
		"twice":      {[]SpendBudgetConfig{ok, ok}, "already set"},
	}
	for name, c := range cases {
		errs := validateSpendBudgets(c.b)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, "; "), c.want) {
			t.Errorf("%s: got %v, want an error naming %q", name, errs, c.want)
		}
	}
	// The block is wired into the execution check.
	c := DefaultConfig()
	c.Execution.LLM.SpendBudgets = []SpendBudgetConfig{{Principal: "user:a", Period: "year", LimitUSD: 1}}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "spend_budgets") {
		t.Fatalf("Validate: got %v, want the spend_budgets error", err)
	}
}
