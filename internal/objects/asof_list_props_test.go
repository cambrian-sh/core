package objects

import (
	"reflect"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2703: the as-of list narrows its candidate read to the properties it
// uses, and reads every predicate when it uses them all.
func TestListProps_NamesWhatTheListReads(t *testing.T) {
	a, b, c, d := prop{Name: "a"}, prop{Name: "b"}, prop{Name: "c"}, prop{Name: "d"}
	got := listProps(checked{Fields: []prop{a}, Where: []cond{{Prop: b}}, OrderBy: []sortKey{{Prop: c}},
		GroupBy: []prop{d}, Metrics: []metric{{Fn: "count"}, {Fn: "sum", Prop: &a}}})
	if want := []string{"a", "b", "c", "d", "a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("listProps = %v, want %v", got, want)
	}
	if got := listProps(checked{Group: true, Metrics: []metric{{Fn: "count"}}}); got == nil || len(got) != 0 {
		t.Errorf("a count alone: listProps = %#v, want an empty non-nil list (read no property)", got)
	}
}

func TestNarrowProps_NilReadsEveryPredicate(t *testing.T) {
	spec := domain.KindSpec{Predicates: map[string]domain.ValueSpec{"a": {Type: "text"}, "b": {Type: "number"}, "c": {Type: "text"}}}
	if got := narrowProps(spec, nil); got != nil {
		t.Errorf("no props: %v, want nil (every predicate)", got)
	}
	if got := narrowProps(spec, []string{"c", "a", "b", "a"}); got != nil {
		t.Errorf("every declared property: %v, want nil (every predicate)", got)
	}
	if got, want := narrowProps(spec, []string{"c", "a", "c"}), []string{"a", "c"}; !reflect.DeepEqual(got, want) {
		t.Errorf("two of three: %v, want %v", got, want)
	}
	if got := narrowProps(spec, []string{}); got == nil || len(got) != 0 {
		t.Errorf("none: %#v, want an empty non-nil filter", got)
	}
}
