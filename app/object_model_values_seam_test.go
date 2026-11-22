package app

import (
	"context"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0165 D13 (ENG-2637): premium registers the model-value source through
// app.Registry; without one the kernel holds the OSS default.

type oneValueSource struct{}

func (oneValueSource) ObjectModelValues(_ context.Context, req domain.ObjectModelValuesRequest) ([][]domain.ObjectModelValue, error) {
	return make([][]domain.ObjectModelValue, len(req.Subjects)), nil
}

type valuesPlugin struct {
	name string
	src  domain.ObjectModelValueSource
}

func (p *valuesPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: p.name, DisplayName: p.name, Version: "test"}
}

func (p *valuesPlugin) Register(r *Registry) error { return r.SetObjectModelValueSource(p.name, p.src) }

func TestObjectModelValueSource_RegisteredReachesOptionsElseNone(t *testing.T) {
	composed, err := applyPlugins(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := objectModelValuesOrDefault(composed.opts.ObjectModelValues).(domain.NoObjectModelValues); !ok {
		t.Fatal("OSS: want domain.NoObjectModelValues")
	}
	composed, err = applyPlugins(Options{Plugins: []Plugin{&valuesPlugin{name: "models", src: oneValueSource{}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := composed.opts.ObjectModelValues.(oneValueSource); !ok {
		t.Fatalf("registered source not in options: %T", composed.opts.ObjectModelValues)
	}
	if _, err := applyPlugins(Options{Plugins: []Plugin{&valuesPlugin{name: "a", src: oneValueSource{}}, &valuesPlugin{name: "b", src: oneValueSource{}}}}); err == nil {
		t.Fatal("two model-value sources must be refused")
	}
	if err := (&Registry{}).SetObjectModelValueSource("x", nil); err == nil {
		t.Fatal("a nil source must be refused")
	}
}
