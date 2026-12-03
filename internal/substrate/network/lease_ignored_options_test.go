package network

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// optionsModels is a StepModels that reports ignored options per chain and
// records the chain it was asked about.
type optionsModels struct {
	StepModels
	asked [][]string
}

func (o *optionsModels) IgnoredOptionsOn(c []string) []string {
	o.asked = append(o.asked, slices.Clone(c))
	return []string{domain.FieldTemperature}
}

// ADR-0195 D8 (amendment 1): the gateway answers for a lease before its first
// call, on the chain that call would walk — the agent's preferred model first,
// then the step allocation and the default.
func TestLeaseIgnoredOptions_UsesTheLeaseChainWithTheAgentPreference(t *testing.T) {
	t.Parallel()
	gw := newTestGateway(5)
	om := &optionsModels{}
	gw.SetStepModels(om)
	gw.SetDefaultModelID("llm:default")
	gw.SetAgentModelPreference(func(agent string) string {
		if agent == "study-agent" {
			return "proxy"
		}
		return ""
	})
	lease, err := gw.Acquire(context.Background(), domain.StepAllocation{Winner: domain.AgentDefinition{ID: "llm:winner"}}, 4096, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if got := gw.LeaseIgnoredOptions(lease, "study-agent"); !slices.Equal(got, []string{"temperature"}) {
		t.Errorf("ignored = %v", got)
	}
	if want := []string{"proxy", "winner", "default"}; len(om.asked) != 1 || !slices.Equal(om.asked[0], want) {
		t.Errorf("chain asked = %v, want %v", om.asked, want)
	}
	gw.LeaseIgnoredOptions(lease, "other")
	if want := []string{"winner", "default"}; !slices.Equal(om.asked[1], want) {
		t.Errorf("chain without a preference = %v, want %v", om.asked[1], want)
	}

	if got := gw.LeaseIgnoredOptions("lease-unknown", "study-agent"); got != nil {
		t.Errorf("an unknown lease reports %v, want nothing", got)
	}
	if got := gw.LeaseIgnoredOptions("", "study-agent"); got != nil {
		t.Errorf("an empty lease reports %v, want nothing", got)
	}
	// A model source without the capability reports nothing.
	gw.SetStepModels(nil)
	if got := gw.LeaseIgnoredOptions(lease, "study-agent"); got != nil {
		t.Errorf("no options source: %v, want nothing", got)
	}
}
