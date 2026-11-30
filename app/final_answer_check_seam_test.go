package app

import (
	"context"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

type refuseAllAnswers struct{ name string }

func (c refuseAllAnswers) Name() string { return c.name }
func (c refuseAllAnswers) CheckFinalAnswer(context.Context, domain.FinalAnswer) (domain.FinalAnswerVerdict, error) {
	return domain.FinalAnswerVerdict{Refusal: "no"}, nil
}

type answerCheckPlugin struct{ check domain.FinalAnswerCheck }

func (p *answerCheckPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: "answer-check-test", DisplayName: "answer-check-test", Version: "test"}
}

func (p *answerCheckPlugin) Register(r *Registry) error {
	return r.AddFinalAnswerCheck("answer-check-test", p.check)
}

// ENG-3236: a plugin's final-answer check reaches Options, which the composition
// root hands the server as a constructor argument (boot_server.go).
func TestFinalAnswerCheck_PluginCheckReachesOptions(t *testing.T) {
	composed, err := applyPlugins(Options{Plugins: []Plugin{&answerCheckPlugin{check: refuseAllAnswers{"study"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := composed.opts.FinalAnswerChecks; len(got) != 1 || got[0].Name() != "study" {
		t.Fatalf("FinalAnswerChecks = %v", got)
	}
	if _, err := applyPlugins(Options{Plugins: []Plugin{&answerCheckPlugin{check: refuseAllAnswers{""}}}}); err == nil {
		t.Fatal("a nameless check must be refused")
	}
}

type namedRecorder struct{ name string }

func (r namedRecorder) Name() string { return r.name }
func (namedRecorder) RecordToolCall(context.Context, domain.ToolCallFacts) error {
	return nil
}

type recorderPlugin struct{ rec domain.ToolCallRecorder }

func (p *recorderPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: "recorder-test", DisplayName: "recorder-test", Version: "test"}
}

func (p *recorderPlugin) Register(r *Registry) error {
	return r.AddToolCallRecorder("recorder-test", p.rec)
}

// ENG-3244: a plugin's tool call recorder reaches Options (and from there the
// server's required constructor argument); a nameless one is refused.
func TestToolCallRecorder_PluginRecorderReachesOptions(t *testing.T) {
	composed, err := applyPlugins(Options{Plugins: []Plugin{&recorderPlugin{rec: namedRecorder{"holds"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := composed.opts.ToolCallRecorders; len(got) != 1 || got[0].Name() != "holds" {
		t.Fatalf("ToolCallRecorders = %v", got)
	}
	if _, err := applyPlugins(Options{Plugins: []Plugin{&recorderPlugin{rec: namedRecorder{""}}}}); err == nil {
		t.Fatal("a nameless recorder must be refused")
	}
}

type namedIntake struct{ name string }

func (i namedIntake) Name() string { return i.name }
func (namedIntake) OpenRequest(context.Context, domain.RequestFacts) (domain.RequestIntakeNote, error) {
	return domain.RequestIntakeNote{}, nil
}

type intakePlugin struct{ intake domain.RequestIntake }

func (p *intakePlugin) Manifest() PluginManifest {
	return PluginManifest{ID: "intake-test", DisplayName: "intake-test", Version: "test"}
}

func (p *intakePlugin) Register(r *Registry) error {
	return r.AddRequestIntake("intake-test", p.intake)
}

// ENG-3271: a plugin's request intake reaches Options (and from there the
// server's required constructor argument); a nameless one is refused.
func TestRequestIntake_PluginIntakeReachesOptions(t *testing.T) {
	composed, err := applyPlugins(Options{Plugins: []Plugin{&intakePlugin{intake: namedIntake{"investigations"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := composed.opts.RequestIntakes; len(got) != 1 || got[0].Name() != "investigations" {
		t.Fatalf("RequestIntakes = %v", got)
	}
	if _, err := applyPlugins(Options{Plugins: []Plugin{&intakePlugin{intake: namedIntake{""}}}}); err == nil {
		t.Fatal("a nameless intake must be refused")
	}
}
