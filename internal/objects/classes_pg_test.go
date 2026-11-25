package objects_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2892: an ungrouped count can name the classification labels of what it
// counted — the union of the tags of every counted row's fence classes,
// under the same fence and in the same snapshot — so a caller that records a
// number derived from the count classifies it by what it counted. A row the
// caller may not see is not counted and adds no label.
func TestPg_CountNamesTheClassesItCounted(t *testing.T) {
	e := newLPEnv(t, "lptest-classes")
	e.seedEvidence("cl-")
	e.mustObserveR("lporder/c1", "status", txt("open"), 0, fixtureEvidenceID("cl-south"), "cl:1")
	e.mustObserveR("lporder/c2", "status", txt("open"), 0, fixtureEvidenceID("cl-global"), "cl:2")
	e.mustObserveR("lporder/c3", "status", txt("open"), 0, fixtureEvidenceID("cl-north"), "cl:3")
	count := domain.ObjectsQuery{Kind: lpOrder, Metrics: []domain.ObjectMetric{{Fn: domain.ObjectMetricCount}}, IncludeClasses: true}

	south := e.list(t, southOnly, count)
	if len(south.Groups) != 1 || south.Groups[0].Metrics[0].Number != 2 || strings.Join(south.Classes, ",") != "r:global,r:south" {
		t.Fatalf("south counted %+v, classes %v", south.Groups, south.Classes)
	}
	north := e.list(t, &domain.TagPredicate{AnyOfClauses: [][]string{{"r:north"}}}, count)
	if north.Groups[0].Metrics[0].Number != 1 || fmt.Sprint(north.Classes) != "[r:north]" {
		t.Fatalf("north counted %+v, classes %v", north.Groups, north.Classes)
	}
	// Without the flag no classes come back; with a grouping or no metric
	// the flag is refused.
	if plain := e.list(t, southOnly, domain.ObjectsQuery{Kind: lpOrder, Metrics: count.Metrics}); plain.Classes != nil {
		t.Fatalf("classes without include_classes: %v", plain.Classes)
	}
	for name, q := range map[string]domain.ObjectsQuery{
		"grouped":   {Kind: lpOrder, Metrics: count.Metrics, GroupBy: []string{"status"}, IncludeClasses: true},
		"no metric": {Kind: lpOrder, IncludeClasses: true},
	} {
		if _, err := e.reader.List(e.ctx, southOnly, q); !errors.Is(err, domain.ErrObjectsInvalid) {
			t.Errorf("%s: %v, want an invalid query", name, err)
		}
	}
}
