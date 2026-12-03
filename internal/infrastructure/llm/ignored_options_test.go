package llm

import (
	"slices"
	"testing"

	"github.com/cambrian-sh/core/internal/config"
)

// ADR-0195 D8 (amendment 1): the kernel says, before a lease's first call, which
// request options no generator able to serve the chain applies. Read from the
// declared capabilities, never a probe.
func TestIgnoredOptionsOn_ReportsWhatNoServingGeneratorApplies(t *testing.T) {
	gens := []config.GeneratorConfig{
		{ID: "direct", Provider: "openai", Model: "m-direct", Endpoint: "http://127.0.0.1:1", TimeoutMs: 1000},
		{ID: "proxy", Provider: "openai", Model: "claude-haiku-5-5", Endpoint: "http://127.0.0.1:1", TimeoutMs: 1000,
			RequestCapabilities: map[string]string{"sampling": "unsupported"}},
		{ID: "proxy2", Provider: "openai", Model: "claude-haiku-5-5", Endpoint: "http://127.0.0.1:1", TimeoutMs: 1000,
			RequestCapabilities: map[string]string{"sampling": "unsupported", "stop": "unsupported"}},
	}
	build := func(t *testing.T, equiv [][]string) *Provider {
		t.Helper()
		p, err := NewProvider(config.LLMProviderConfig{Default: "direct", Generators: gens,
			EquivalentGenerators: equiv,
			Health:               config.HealthConfig{FailureThreshold: 5, CooldownMs: 60000}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := build(t, nil)
	cases := []struct {
		name  string
		chain []string
		want  []string
	}{
		{"a proxy alone", []string{"proxy"}, []string{"temperature"}},
		{"a direct generator", []string{"direct"}, nil},
		// direct is not a fallback of proxy (no equivalence), so it never serves.
		{"an unadmitted fallback does not count", []string{"proxy", "direct"}, []string{"temperature"}},
		{"unknown ids are skipped", []string{"nope", "proxy2"}, []string{"temperature", "stop"}},
		{"no registered candidate", []string{"nope"}, nil},
		{"empty chain", nil, nil},
	}
	for _, c := range cases {
		if got := p.IgnoredOptionsOn(c.chain); !slices.Equal(got, c.want) {
			t.Errorf("%s: IgnoredOptionsOn(%v) = %v, want %v", c.name, c.chain, got, c.want)
		}
	}

	// An admitted fallback that applies the option means it may be applied: report
	// only what every serving generator ignores.
	q := build(t, [][]string{{"proxy", "direct"}, {"proxy2", "proxy"}})
	if got := q.IgnoredOptionsOn([]string{"proxy", "direct"}); len(got) != 0 {
		t.Errorf("proxy with an equivalent direct fallback: %v, want nothing", got)
	}
	if got := q.IgnoredOptionsOn([]string{"proxy2", "proxy"}); !slices.Equal(got, []string{"temperature"}) {
		t.Errorf("proxy2 with proxy as fallback: %v, want [temperature] (proxy applies stop)", got)
	}
}
