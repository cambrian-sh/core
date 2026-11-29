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
