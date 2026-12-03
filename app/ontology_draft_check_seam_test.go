package app

import (
	"context"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

type namedDraftCheck struct{ name string }

func (c namedDraftCheck) Name() string { return c.name }
func (namedDraftCheck) Check(context.Context, string, domain.OntologyDoc, domain.PrincipalRef) []domain.OntologyDraftFinding {
	return nil
}

type draftCheckPlugin struct{ check domain.OntologyDraftCheck }

func (p *draftCheckPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: "draft-check-test", DisplayName: "draft-check-test", Version: "test"}
}

func (p *draftCheckPlugin) Register(r *Registry) error {
	return r.AddOntologyDraftCheck("draft-check-test", p.check)
}

// ENG-3462: a plugin's ontology draft check reaches Options, which the
// composition root hands ontology.NewDrafts as a constructor argument
// (boot_plugins.go); a nameless one is refused.
func TestOntologyDraftCheck_PluginCheckReachesOptions(t *testing.T) {
	composed, err := applyPlugins(Options{Plugins: []Plugin{&draftCheckPlugin{check: namedDraftCheck{"source_join"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := composed.opts.OntologyDraftChecks; len(got) != 1 || got[0].Name() != "source_join" {
		t.Fatalf("OntologyDraftChecks = %v", got)
	}
	if _, err := applyPlugins(Options{Plugins: []Plugin{&draftCheckPlugin{check: namedDraftCheck{""}}}}); err == nil {
		t.Fatal("a nameless check must be refused")
	}
}
