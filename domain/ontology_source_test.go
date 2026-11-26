package domain

import (
	"strings"
	"testing"
)

func boundKind(b *SourceBinding) KindSpec {
	return KindSpec{Kind: "reading", Predicates: map[string]ValueSpec{"temp": {Type: "number", Source: b}}}
}

// ADR-0180 D8: a source binding and a source join are validated declarations.
func TestSourceBinding_ValidatedAtRegistryConstruction(t *testing.T) {
	ok := []*SourceBinding{
		{Source: "plant-historian", Tag: "kiln.temp", Unit: "degC"},
		{Source: "wh", Table: "sales.orders", Column: "amount", Unit: "EUR"},
	}
	for _, b := range ok {
		if _, err := NewKindRegistry([]KindSpec{boundKind(b)}, nil); err != nil {
			t.Errorf("%+v: %v", b, err)
		}
	}
	for name, c := range map[string]struct {
		b    *SourceBinding
		want string
	}{
		"no source":        {&SourceBinding{Tag: "a"}, "names no source"},
		"table and tag":    {&SourceBinding{Source: "s", Table: "t", Tag: "a", Column: "c"}, "exactly one"},
		"neither":          {&SourceBinding{Source: "s"}, "exactly one"},
		"table, no column": {&SourceBinding{Source: "s", Table: "t"}, "names its column"},
		"sql in table":     {&SourceBinding{Source: "s", Table: "t; drop", Column: "c"}, "plain identifier"},
		"qualified column": {&SourceBinding{Source: "s", Table: "t", Column: "a.b"}, "plain identifier"},
	} {
		_, err := NewKindRegistry([]KindSpec{boundKind(c.b)}, nil)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	join := func(j *SourceJoin) []RelationSpec {
		return []RelationSpec{{Name: "placed_by", Family: "relation", Join: j}}
	}
	if _, err := NewRelationRegistry(join(&SourceJoin{Source: "wh", FromTable: "s.orders", ToTable: "s.customers",
		On: []SourceJoinKey{{From: "customer_id", To: "id"}}})); err != nil {
		t.Fatal(err)
	}
	for name, j := range map[string]*SourceJoin{
		"no source": {FromTable: "a", ToTable: "b", On: []SourceJoinKey{{From: "x", To: "y"}}},
		"no keys":   {Source: "wh", FromTable: "a", ToTable: "b"},
		"bad table": {Source: "wh", FromTable: "a b", ToTable: "b", On: []SourceJoinKey{{From: "x", To: "y"}}},
		"bad key":   {Source: "wh", FromTable: "a", ToTable: "b", On: []SourceJoinKey{{From: "x.y", To: "y"}}},
	} {
		if _, err := NewRelationRegistry(join(j)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Declaring, changing or removing a binding or join is an additive change:
// it re-interprets no written value, and it still goes through approval.
func TestSourceBinding_ChangesAreAdditiveAndNamed(t *testing.T) {
	cur := OntologyDoc{Kinds: []KindSpec{boundKind(nil)}, Relations: []RelationSpec{{Name: "placed_by", Family: "relation"}}}
	next := OntologyDoc{Kinds: []KindSpec{boundKind(&SourceBinding{Source: "h", Tag: "kiln.temp", Unit: "degC"})},
		Relations: []RelationSpec{{Name: "placed_by", Family: "relation", Join: &SourceJoin{Source: "wh", FromTable: "o", ToTable: "c",
			On: []SourceJoinKey{{From: "cid", To: "id"}}}}}}
	ch := ClassifyOntologyChange(cur, next)
	if len(ch) != 2 || MaxChangeClass(ch) != ChangeAdditive {
		t.Fatalf("changes %+v", ch)
	}
	joined := ch[0].Detail + " | " + ch[1].Detail
	if !strings.Contains(joined, "source binding none -> h:kiln.temp.[degC]") || !strings.Contains(joined, "source join none -> wh:o->c(cid=id)") {
		t.Fatalf("details %q", joined)
	}
	if got := ClassifyOntologyChange(next, cur); len(got) != 2 || MaxChangeClass(got) != ChangeAdditive {
		t.Fatalf("removal %+v", got)
	}
	doc, err := ParseOntologyChange(`{"kinds":[{"kind":"reading","predicates":{"temp":{"type":"number","source":{"source":"h","tag":"kiln.temp","unit":"degC"}}}}],
		"relations":[{"name":"placed_by","family":"relation","join":{"source":"wh","from_table":"o","to_table":"c","on":[{"from":"cid","to":"id"}]}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if b := doc.SourceBindings()["reading.temp"]; b.Tag != "kiln.temp" || b.Unit != "degC" {
		t.Fatalf("bindings %+v", doc.SourceBindings())
	}
	if j := doc.SourceJoins()["placed_by"]; j.ToTable != "c" || len(j.On) != 1 {
		t.Fatalf("joins %+v", doc.SourceJoins())
	}
}
