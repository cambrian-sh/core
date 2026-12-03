package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
)

// replayProvider is a one-generator Provider on endpoint in the given replay mode.
func replayProvider(t *testing.T, endpoint, mode, dir string, log *slog.Logger) *Provider {
	t.Helper()
	rr, err := NewRecordReplay(mode, dir, log)
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewProvider(config.LLMProviderConfig{
		Default: "g",
		Generators: []config.GeneratorConfig{
			{ID: "g", Provider: "openai", Model: "claude-haiku-5-5", Endpoint: endpoint, TimeoutMs: 5000, NativeTools: true},
		},
		Health: config.HealthConfig{FailureThreshold: 5, CooldownMs: 60000},
	}, log, WithRecordReplay(rr))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func studyRequest(question string) domain.GenerateRequest {
	temp := float32(0.7)
	return domain.GenerateRequest{
		System:   []domain.SystemBlock{{Text: "You are a study designer.", Cache: true}},
		Messages: []domain.ModelMessage{domain.UserMessage(question)},
		Tools:    []domain.ToolDefinition{{Name: "design_study", Parameters: []byte(`{"type":"object"}`)}},
		Options:  domain.RequestOptions{MaxTokens: 1024, Temperature: &temp},
	}
}

func recordFiles(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// A recorded call is stored with its model, prompt and tool-schema versions and
// inputs, and replayed without reaching the endpoint.
func TestReplay_RecordThenReplayServesTheRecordedOutput(t *testing.T) {
	dir := t.TempDir()
	live := respondServer(t, 200, okBody(`"scrap rises with tool wear"`, "stop"))
	rec := replayProvider(t, live.srv.URL, ReplayRecord, dir, nil)
	req := studyRequest("Is scrap on line three higher with worn tools?")
	want, _, err := rec.GenerateOn(context.Background(), []string{"g"}, req)
	if err != nil {
		t.Fatal(err)
	}
	files := recordFiles(t, dir)
	if len(files) != 1 {
		t.Fatalf("recordings = %v, want one", files)
	}
	var r replayRecord
	b, _ := os.ReadFile(files[0])
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	if r.Model != "claude-haiku-5-5" || r.Generator != "g" || r.Response.Text != want.Text {
		t.Errorf("record = model %q generator %q text %q", r.Model, r.Generator, r.Response.Text)
	}
	if r.Parts.PromptVersion == "" || r.Parts.ToolSchema == "" || r.Parts.Inputs == "" || len(r.Parts.MessageHashes) != 1 {
		t.Errorf("record parts incomplete: %+v", r.Parts)
	}
	if len(r.Request.Messages) != 1 || r.Request.Messages[0].Content != req.Messages[0].Content {
		t.Errorf("record must carry the inputs: %+v", r.Request.Messages)
	}

	dead := respondServer(t, 500, `{}`)
	rep := replayProvider(t, dead.srv.URL, ReplayReplay, dir, nil)
	got, _, err := rep.GenerateOn(context.Background(), []string{"g"}, req)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if got.Text != want.Text || got.StopReason != want.StopReason || got.Usage != want.Usage {
		t.Errorf("replayed %+v, recorded %+v", got, want)
	}
	if dead.hits.Load() != 0 {
		t.Errorf("a replayed call reached the endpoint %d time(s)", dead.hits.Load())
	}
}

// The n-th identical request replays the n-th recorded output, so a run that asks
// the same thing twice and got two answers repeats both.
func TestReplay_RepeatedRequestsReplayInOrder(t *testing.T) {
	dir := t.TempDir()
	inner := &scriptedRG{replies: []domain.GenerateResponse{{Text: "first"}, {Text: "second"}}}
	rr, _ := NewRecordReplay(ReplayRecord, dir, nil)
	g := rr.wrap(inner, "g", "m", "agent_step").(*replayGenerator)
	req := studyRequest("same question")
	for _, want := range []string{"first", "second"} {
		if out, err := g.GenerateRequest(context.Background(), req); err != nil || out.Text != want {
			t.Fatalf("record: %q %v, want %q", out.Text, err, want)
		}
	}
	rr2, _ := NewRecordReplay(ReplayReplay, dir, nil)
	g2 := rr2.wrap(&scriptedRG{}, "g", "m", "agent_step").(*replayGenerator)
	for _, want := range []string{"first", "second"} {
		if out, err := g2.GenerateRequest(context.Background(), req); err != nil || out.Text != want {
			t.Fatalf("replay: %q %v, want %q", out.Text, err, want)
		}
	}
	_, err := g2.GenerateRequest(context.Background(), req)
	if !errors.Is(err, ErrReplayMiss) || !strings.Contains(err.Error(), "recorded 2 time(s); this is call 3") {
		t.Errorf("a third call must be a divergence naming the count: %v", err)
	}
}

// A request that differs from the recorded run is refused, never sent to the model
// or another generator, and the first divergence names the part that differs.
func TestReplay_DivergenceIsRefusedAndReported(t *testing.T) {
	dir := t.TempDir()
	live := respondServer(t, 200, okBody(`"ok"`, "stop"))
	rec := replayProvider(t, live.srv.URL, ReplayRecord, dir, nil)
	req := studyRequest("question one")
	req.Messages = append(req.Messages, domain.ModelMessage{Role: domain.RoleAssistant, Content: "thinking"},
		domain.UserMessage("go on"))
	if _, _, err := rec.GenerateOn(context.Background(), []string{"g"}, req); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logBuf, nil))
	dead := respondServer(t, 200, okBody(`"live"`, "stop"))
	rep := replayProvider(t, dead.srv.URL, ReplayReplay, dir, log)

	changed := studyRequest("question one")
	changed.Messages = append(changed.Messages, domain.ModelMessage{Role: domain.RoleAssistant, Content: "thinking"},
		domain.UserMessage("go on, differently"))
	_, _, err := rep.GenerateOn(context.Background(), []string{"g"}, changed)
	if !errors.Is(err, ErrReplayMiss) {
		t.Fatalf("err = %v, want ErrReplayMiss", err)
	}
	if !strings.Contains(err.Error(), "differs at message 2 (user)") {
		t.Errorf("divergence must name the first differing message: %v", err)
	}
	if dead.hits.Load() != 0 {
		t.Error("a divergent replayed call must not reach the model")
	}
	if !strings.Contains(logBuf.String(), `"msg":"llm_replay_divergence"`) || !strings.Contains(logBuf.String(), `"first":true`) {
		t.Errorf("the first divergence must be logged:\n%s", logBuf.String())
	}

	sys := studyRequest("question one")
	sys.System = []domain.SystemBlock{{Text: "You are a different agent."}}
	if _, _, err := rep.GenerateOn(context.Background(), []string{"g"}, sys); err == nil ||
		!strings.Contains(err.Error(), "the system instructions") {
		t.Errorf("a changed prompt version must be named: %v", err)
	}
	if classifyForFallback(context.Background(), err) != noFallback {
		t.Error("a replay miss must never fall back to another generator")
	}
}

// A streamed call is recorded when the stream ends and replayed as a stream whose
// final chunk carries the whole response.
func TestReplay_StreamRecordedAndReplayed(t *testing.T) {
	dir := t.TempDir()
	inner := &scriptedRG{replies: []domain.GenerateResponse{{Text: "streamed answer", StopReason: domain.StopEndTurn,
		Usage: domain.GenerateUsage{Input: 3, Output: 2}}}}
	rr, _ := NewRecordReplay(ReplayRecord, dir, nil)
	g := rr.wrap(inner, "g", "m", "agent_step").(*replayGenerator)
	req := studyRequest("stream it")
	ch, err := g.StreamRequest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	text, final := drain(t, ch)
	if final == nil || text == "" {
		t.Fatalf("live stream: text %q final %v", text, final)
	}
	if n := len(recordFiles(t, dir)); n != 1 {
		t.Fatalf("recordings after the stream = %d", n)
	}
	rr2, _ := NewRecordReplay(ReplayReplay, dir, nil)
	g2 := rr2.wrap(&scriptedRG{}, "g", "m", "agent_step").(*replayGenerator)
	ch2, err := g2.StreamRequest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	text2, final2 := drain(t, ch2)
	if text2 != "streamed answer" || final2 == nil || final2.Usage.Input != 3 || final2.StopReason != domain.StopEndTurn {
		t.Errorf("replayed stream: %q %+v", text2, final2)
	}
}

// The layer forwards every capability of its inner, like every decorator.
func TestReplay_ForwardsCapabilities(t *testing.T) {
	rr, _ := NewRecordReplay(ReplayRecord, t.TempDir(), nil)
	if domain.SupportsToolCalling(rr.wrap(plainGen{}, "g", "m", "p")) {
		t.Error("must not report tool calling for a text-only inner")
	}
	g := rr.wrap(&scriptedRG{}, "g", "m", "p")
	rg, ok := domain.AsRequestGenerator(g)
	if !ok || rg.Capabilities().ResponseSchema != domain.LevelBestEffort {
		t.Error("must forward the RequestGenerator capability and its Capabilities")
	}
	if _, ok := domain.AsRequestGenerator(rr.wrap(plainGen{}, "g", "m", "p")); ok {
		t.Error("must not claim GenerateRequest for an inner without it")
	}
}

func TestNewRecordReplay_Modes(t *testing.T) {
	if rr, err := NewRecordReplay("off", "", nil); rr != nil || err != nil {
		t.Errorf("off = %v, %v", rr, err)
	}
	if _, err := NewRecordReplay(ReplayReplay, filepath.Join(t.TempDir(), "missing"), nil); err == nil {
		t.Error("replay over a missing directory must fail at boot")
	}
	if _, err := NewRecordReplay("rewind", t.TempDir(), nil); err == nil {
		t.Error("an unknown mode must fail")
	}
	dir := filepath.Join(t.TempDir(), "new")
	if _, err := NewRecordReplay(ReplayRecord, dir, nil); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		t.Error("record must create its directory")
	}
}
