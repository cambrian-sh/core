package app

import (
	"context"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

type linkObsPlugin struct {
	name string
	obs  domain.LinkObserver
}

func (p *linkObsPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: p.name, DisplayName: p.name, Version: "test"}
}

func (p *linkObsPlugin) Register(r *Registry) error {
	r.AddLinkObserver(p.obs)
	return nil
}

// ENG-2419: a plugin-registered link observer reaches Options, fanned out with
// a directly-set one, so the review lane the kernel builds from
// opts.LinkObserver tells every one of them about a confirmation.
func TestLinkObserver_ReachesOptionsAndFansOut(t *testing.T) {
	direct, a, b := &recordingLinkObserver{}, &recordingLinkObserver{}, &recordingLinkObserver{}
	composed, err := applyPlugins(Options{
		LinkObserver: direct,
		Plugins:      []Plugin{&linkObsPlugin{name: "ingress", obs: a}, &linkObsPlugin{name: "other", obs: b}},
	})
	if err != nil {
		t.Fatalf("applyPlugins: %v", err)
	}
	if composed.opts.LinkObserver == nil {
		t.Fatal("registered link observers never reached Options")
	}
	composed.opts.LinkObserver.LinksConfirmed(context.Background(), "ns", []domain.Link{{ID: "l1"}})
	composed.opts.LinkObserver.LinksRetracted(context.Background(), "ns", []domain.Link{{ID: "l2"}})
	for name, r := range map[string]*recordingLinkObserver{"direct": direct, "a": a, "b": b} {
		if len(r.links) != 1 || r.links[0][0].ID != "l1" || r.namespaces[0] != "ns" {
			t.Errorf("observer %s saw %+v, want one confirmation", name, r.links)
		}
		if len(r.retracted) != 1 || r.retracted[0][0].ID != "l2" || r.retractNS[0] != "ns" {
			t.Errorf("observer %s saw retractions %+v, want one", name, r.retracted)
		}
	}
}

func TestLinkObserver_NoneRegisteredStaysNil(t *testing.T) {
	composed, err := applyPlugins(Options{})
	if err != nil {
		t.Fatalf("applyPlugins: %v", err)
	}
	if composed.opts.LinkObserver != nil {
		t.Fatal("OSS default must be nil so the review lane stays one nil check")
	}
}
