package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
)

// ADR-0195 D8 as amended by the owner (3 Dec 2026): every model call records,
// on the run trace, the model the generator sends, the settings sent and
// whether the provider path applied them. A generator declared sampling
// unsupported (the claudebox proxy) does not send the temperature, and the
// trace says it was requested and not applied; nothing is refused.
func TestRunTrace_RecordsModelAndSamplingAppliedPerCall(t *testing.T) {
	directSrv, directCap := captureServer(t, okBody(`"ok"`, "stop"))
	proxySrv, proxyCap := captureServer(t, okBody(`"ok"`, "stop"))
	p, err := NewProvider(config.LLMProviderConfig{
		Default: "proxy",
		Generators: []config.GeneratorConfig{
			{ID: "direct", Provider: "openai", Model: "model-direct", Endpoint: directSrv.URL, TimeoutMs: 5000},
			{ID: "proxy", Provider: "openai", Model: "claude-haiku-5-5", Endpoint: proxySrv.URL, TimeoutMs: 5000,
				RequestCapabilities: map[string]string{"sampling": "unsupported"}},
		},
		Health: config.HealthConfig{FailureThreshold: 5, CooldownMs: 60000},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := &memTracer{}
	p.SetRunTracer(tr)

	temp := float32(0.7)
	req := domain.UserPrompt("design the study")
	req.Options.Temperature = &temp
	req.Options.MaxTokens = 2048

	if _, _, err := p.GenerateOn(context.Background(), []string{"direct"}, req); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.GenerateOn(context.Background(), []string{"proxy"}, req); err != nil {
		t.Fatalf("a sampling-unsupported generator must serve the call, not refuse it: %v", err)
	}
	_, _, dbody, _ := directCap.get()
	if dbody["temperature"] == nil {
		t.Errorf("the direct generator must send the temperature: %v", dbody)
	}
	_, _, pbody, _ := proxyCap.get()
	if _, ok := pbody["temperature"]; ok {
		t.Errorf("the proxy request carried temperature %v; a sampling-unsupported generator must not send it", pbody["temperature"])
	}

	spans := tr.all()
	if len(spans) != 2 {
		t.Fatalf("spans = %d, want 2", len(spans))
	}
	direct, proxy := spans[0].Attributes, spans[1].Attributes
	for name, a := range map[string]map[string]any{"direct": direct, "proxy": proxy} {
		if a[domain.GenAIRequestTemperature] != temp || a[domain.GenAIRequestMaxTokens] != 2048 {
			t.Errorf("%s span: settings sent temperature %v max_tokens %v", name, a[domain.GenAIRequestTemperature], a[domain.GenAIRequestMaxTokens])
		}
	}
	if direct["cambrian.generator.model"] != "model-direct" || proxy["cambrian.generator.model"] != "claude-haiku-5-5" {
		t.Errorf("model ids recorded: %v / %v", direct["cambrian.generator.model"], proxy["cambrian.generator.model"])
	}
	if direct["cambrian.request.temperature_applied"] != true {
		t.Errorf("direct span: temperature_applied = %v, want true", direct["cambrian.request.temperature_applied"])
	}
	if proxy["cambrian.request.temperature_applied"] != false {
		t.Errorf("proxy span: temperature_applied = %v, want false (ignored %v)", proxy["cambrian.request.temperature_applied"], proxy["cambrian.response.ignored"])
	}

	// A call that asks for no temperature records none and claims nothing.
	if _, _, err := p.GenerateOn(context.Background(), []string{"proxy"}, domain.UserPrompt("x")); err != nil {
		t.Fatal(err)
	}
	last := tr.all()[2].Attributes
	if _, ok := last[domain.GenAIRequestTemperature]; ok {
		t.Errorf("no temperature asked, but one recorded: %v", last[domain.GenAIRequestTemperature])
	}
	if _, ok := last["cambrian.request.temperature_applied"]; ok {
		t.Error("no temperature asked: temperature_applied must be absent")
	}
}

// ENG-3422: with execution.trace.enabled off (no run tracer) each call is still
// recorded, as one llm_call_settings log line carrying the generator, its model,
// the settings sent and whether the temperature was applied; no prompt or reply.
func TestRunTraceOff_LogsModelAndSettingsPerCall(t *testing.T) {
	proxySrv, _ := captureServer(t, okBody(`"ok"`, "stop"))
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	p, err := NewProvider(config.LLMProviderConfig{
		Default: "proxy",
		Generators: []config.GeneratorConfig{
			{ID: "proxy", Provider: "openai", Model: "claude-haiku-5-5", Endpoint: proxySrv.URL, TimeoutMs: 5000,
				RequestCapabilities: map[string]string{"sampling": "unsupported"}},
		},
		Health: config.HealthConfig{FailureThreshold: 5, CooldownMs: 60000},
	}, log)
	if err != nil {
		t.Fatal(err)
	}
	temp := float32(0.7)
	req := domain.UserPrompt("a secret prompt")
	req.Options.Temperature = &temp
	req.Options.MaxTokens = 2048
	if _, _, err := p.GenerateOn(context.Background(), []string{"proxy"}, req); err != nil {
		t.Fatal(err)
	}

	var line map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == "llm_call_settings" {
			line = m
		}
	}
	if line == nil {
		t.Fatalf("no llm_call_settings line in the log:\n%s", buf.String())
	}
	if line["generator"] != "proxy" || line["cambrian.generator.model"] != "claude-haiku-5-5" {
		t.Errorf("generator/model = %v / %v", line["generator"], line["cambrian.generator.model"])
	}
	if line[domain.GenAIRequestMaxTokens] != float64(2048) || line[domain.GenAIRequestTemperature] == nil {
		t.Errorf("settings sent: temperature %v max_tokens %v", line[domain.GenAIRequestTemperature], line[domain.GenAIRequestMaxTokens])
	}
	if line["cambrian.request.temperature_applied"] != false {
		t.Errorf("temperature_applied = %v, want false", line["cambrian.request.temperature_applied"])
	}
	if strings.Contains(buf.String(), "a secret prompt") {
		t.Error("the untraced record must not carry the prompt")
	}
}
