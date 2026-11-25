package ontology

import (
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/objects"
)

// ENG-1114: which properties a declarations change makes stale in a table's
// rows — the set reads of a rebuilding table are refused on.
func TestChangedProperties(t *testing.T) {
	kind := func(table bool, open bool, preds map[string]domain.ValueSpec) domain.KindSpec {
		return domain.KindSpec{Kind: "cp", Table: table, Open: open, Predicates: preds}
	}
	base := kind(true, false, map[string]domain.ValueSpec{"a": {Type: "text"}, "b": {Type: "number"}})
	st := func(ns string, spec domain.KindSpec) *state {
		t.Helper()
		seed := base // the boot declarations; a state without a namespace is just them, as spec
		if ns == "" {
			seed = spec
		}
		b, err := build(domain.OntologyDoc{Kinds: []domain.KindSpec{seed}}, 1, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if ns == "" {
			return b
		}
		snap, err := domain.NewOntologySnapshot(ns, 2, domain.OntologyDoc{Kinds: []domain.KindSpec{spec}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return b.with(ns, snap)
	}
	tbl := []objects.Table{{Kind: "cp", Name: objects.TableName("cp")}}
	for name, tc := range map[string]struct {
		prev, next *state
		want       string
	}{
		"property added":      {st("", base), st("n", kind(true, false, map[string]domain.ValueSpec{"a": {Type: "text"}, "b": {Type: "number"}, "c": {Type: "text"}})), "c"},
		"property redeclared": {st("", base), st("n", kind(true, false, map[string]domain.ValueSpec{"a": {Type: "text", Indexed: true}, "b": {Type: "number"}})), "a"},
		"kind field changed":  {st("", base), st("n", kind(true, true, base.Predicates)), objects.AllProperties},
		"new table":           {st("", kind(false, false, base.Predicates)), st("n", base), objects.AllProperties},
		"no spec change":      {st("", base), st("", base), objects.AllProperties},
	} {
		got := strings.Join(changedProperties(tc.prev, tc.next, tbl)[objects.TableName("cp")], ",")
		if got != tc.want {
			t.Errorf("%s: changed %q, want %q", name, got, tc.want)
		}
	}
}

// Stop is safe without Start (the kernel stops every lifecycle it built);
// Start/Stop with a walk is TestPg_ENG1114_ApplyReturnsBeforeTheRebuildAndReadsWaitForIt
// under the package's goleak TestMain.
func TestRebuilder_StopWithoutStart(t *testing.T) {
	newRebuilder(&Ontology{}).Stop()
}
