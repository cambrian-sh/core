package app

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"testing"

	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/storage"
	"github.com/cambrian-sh/core/internal/substrate/operator"
)

// CAMBR-FT123 / owner decision CAMBR-QN49: a spend-budget write goes through
// the config writer, which validates the whole list, stores it, and applies it
// live. A rejected write stores nothing and changes no budget.

type budgetWriteProbe struct {
	inForce  []config.SpendBudgetConfig
	checkErr error
	applyOK  bool
	applied  [][]config.SpendBudgetConfig
}

func budgetWriter(t *testing.T, p *budgetWriteProbe) (configWriteSource, *storage.BoltConfigStore) {
	t.Helper()
	store, err := storage.OpenConfigStore(filepath.Join(t.TempDir(), "config.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return configWriteSource{
		store:             store,
		liveSpendBudgets:  func() []config.SpendBudgetConfig { return append([]config.SpendBudgetConfig(nil), p.inForce...) },
		checkSpendBudgets: func([]config.SpendBudgetConfig) error { return p.checkErr },
		applySpendBudgets: func(_ context.Context, bs []config.SpendBudgetConfig) bool {
			p.applied = append(p.applied, bs)
			return p.applyOK
		},
	}, store
}

func storedBudgets(t *testing.T, store *storage.BoltConfigStore) any {
	t.Helper()
	o, err := store.Overrides()
	if err != nil {
		t.Fatal(err)
	}
	return o[spendBudgetsKey]
}

func TestSpendBudgetWrite_ReplacesTheBudgetAndAppliesItLive(t *testing.T) {
	p := &budgetWriteProbe{applyOK: true, inForce: []config.SpendBudgetConfig{
		{Principal: "system:kernel", Period: "day", LimitUSD: 1},
		{Principal: "user:alice", Period: "day", LimitUSD: 3},
	}}
	w, store := budgetWriter(t, p)
	out, err := w.SetConfig(context.Background(), map[string]float64{"execution.llm.spend_budgets.system:kernel.day": 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Effect != operator.EffectLive || !out[0].Set {
		t.Fatalf("outcome %+v, want a stored live write", out)
	}
	if len(p.applied) != 1 || len(p.applied[0]) != 2 || p.applied[0][0].LimitUSD != 2 || p.applied[0][1].LimitUSD != 3 {
		t.Fatalf("applied %+v, want the kernel's limit replaced and alice's kept", p.applied)
	}
	if storedBudgets(t, store) == nil {
		t.Fatal("the budget list was not stored")
	}
}

func TestSpendBudgetWrite_AddsANewBudgetAndReportsRestartWhenNotApplied(t *testing.T) {
	p := &budgetWriteProbe{applyOK: false}
	w, store := budgetWriter(t, p)
	out, _ := w.SetConfig(context.Background(), map[string]float64{"execution.llm.spend_budgets.user:bob.month": 5})
	if len(out) != 1 || out[0].Effect != operator.EffectRestartRequired || !out[0].Set {
		t.Fatalf("outcome %+v, want stored and restart-required", out)
	}
	if len(p.applied) != 1 || len(p.applied[0]) != 1 || p.applied[0][0] != (config.SpendBudgetConfig{Principal: "user:bob", Period: "month", LimitUSD: 5}) {
		t.Fatalf("applied %+v, want bob's new monthly budget", p.applied)
	}
	if storedBudgets(t, store) == nil {
		t.Fatal("the budget list was not stored")
	}
}

func TestSpendBudgetWrite_RejectsAndChangesNothing(t *testing.T) {
	cases := map[string]struct {
		v        float64
		checkErr error
		noMeter  bool
	}{
		"zero":            {v: 0},
		"negative":        {v: -1},
		"not a number":    {v: math.NaN()},
		"infinite":        {v: math.Inf(1)},
		"check refuses":   {v: 2, checkErr: errors.New(`generator "x" has no output cap`)},
		"no budget meter": {v: 2, noMeter: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p := &budgetWriteProbe{applyOK: true, checkErr: c.checkErr,
				inForce: []config.SpendBudgetConfig{{Principal: "system:kernel", Period: "day", LimitUSD: 1}}}
			w, store := budgetWriter(t, p)
			if c.noMeter {
				w.liveSpendBudgets = nil
			}
			out, _ := w.SetConfig(context.Background(), map[string]float64{"execution.llm.spend_budgets.system:kernel.day": c.v})
			if len(out) != 1 || out[0].Effect != operator.EffectRejected || out[0].Set || out[0].Error == "" {
				t.Fatalf("outcome %+v, want a rejection with a reason", out)
			}
			if len(p.applied) != 0 || storedBudgets(t, store) != nil {
				t.Fatalf("a rejected write applied %+v or stored a list", p.applied)
			}
		})
	}
}

func TestSpendBudgetKey_ParsesPrincipalAndPeriod(t *testing.T) {
	for key, want := range map[string][3]string{
		"execution.llm.spend_budgets.system:kernel.day": {"system:kernel", "day", "ok"},
		"execution.llm.spend_budgets.user:a.b.month":    {"user:a.b", "month", "ok"},
		"execution.llm.spend_budgets.day":               {"", "", ""},
		"execution.llm.spend_budgets.user:a.":           {"", "", ""},
		"execution.llm.spend_budgets":                   {"", "", ""},
		"execution.llm.other.user:a.day":                {"", "", ""},
	} {
		p, per, ok := spendBudgetKey(key)
		if got := [3]string{p, per, map[bool]string{true: "ok"}[ok]}; got != want {
			t.Errorf("%s: got %v, want %v", key, got, want)
		}
	}
}
