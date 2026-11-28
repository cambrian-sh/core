package domain

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// ADR-0187 D1, D3, D4, U1-U6 (ENG-3106): annotations of kinds and properties.

func annKinds(kindAnn, propAnn *Annotation) OntologyDoc {
	return OntologyDoc{Kinds: []KindSpec{{Kind: "stop", Table: true, Annotation: kindAnn,
		Predicates: map[string]ValueSpec{"crowd": {Type: "number", Annotation: propAnn}}}}}
}

func approved(desc string) *Annotation {
	at := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	return &Annotation{Description: desc, Synonyms: []string{"load"}, Source: "package:gtfs@1", ApprovedBy: "person:afsin", ApprovedAt: &at}
}

func classesOf(changes []OntologyChange) string {
	var out []string
	for _, c := range changes {
		out = append(out, string(c.Class)+" "+c.Subject+": "+c.Detail)
	}
	return strings.Join(out, "; ")
}

// U1, U2: adding, editing or removing a kind's or a property's annotation is
// additive ("annotation changed"); the kind shell ignores it.
func TestAnnotation_U1_U2_ChangesAreAdditive(t *testing.T) {
	for name, c := range map[string]struct{ old, nw OntologyDoc }{
		"kind added":       {annKinds(nil, nil), annKinds(approved("a stop"), nil)},
		"kind edited":      {annKinds(approved("a stop"), nil), annKinds(approved("a bus stop"), nil)},
		"kind removed":     {annKinds(approved("a stop"), nil), annKinds(nil, nil)},
		"property added":   {annKinds(nil, nil), annKinds(nil, approved("riders waiting"))},
		"property edited":  {annKinds(nil, approved("riders")), annKinds(nil, approved("riders waiting"))},
		"property removed": {annKinds(nil, approved("riders")), annKinds(nil, nil)},
	} {
		got := ClassifyOntologyChange(c.old, c.nw)
		if len(got) != 1 || got[0].Class != ChangeAdditive || got[0].Detail != "annotation changed" || MaxChangeClass(got) != ChangeAdditive {
			t.Fatalf("%s: %s", name, classesOf(got))
		}
	}
	if !reflect.DeepEqual(kindShell(KindSpec{Kind: "k", Annotation: approved("x")}), kindShell(KindSpec{Kind: "k"})) {
		t.Fatal("the kind shell compares annotations")
	}
	// Only the approval moving is a change too (who approved is on record).
	a, b := approved("a stop"), approved("a stop")
	b.ApprovedBy = "person:other"
	if got := ClassifyOntologyChange(annKinds(a, nil), annKinds(b, nil)); len(got) != 1 || got[0].Detail != "annotation changed" {
		t.Fatalf("approver change: %s", classesOf(got))
	}
	if got := ClassifyOntologyChange(annKinds(approved("same"), nil), annKinds(approved("same"), nil)); len(got) != 0 {
		t.Fatalf("an unchanged annotation: %s", classesOf(got))
	}
}

// U3: an annotation riding with a breaking change keeps the change breaking.
func TestAnnotation_U3_WithABreakingFieldStaysBreaking(t *testing.T) {
	old := annKinds(nil, nil)
	nw := annKinds(approved("a stop"), approved("riders"))
	nw.Kinds[0].Predicates["crowd"] = ValueSpec{Type: "text", Annotation: approved("riders")}
	nw.Kinds[0].Policy = "designated_actor"
	got := ClassifyOntologyChange(old, nw)
	if MaxChangeClass(got) != ChangeBreaking {
		t.Fatalf("classified %s: %s", MaxChangeClass(got), classesOf(got))
	}
	if !strings.Contains(classesOf(got), "annotation changed") {
		t.Fatalf("the annotation change is not listed: %s", classesOf(got))
	}
}

// U4: the strict parse accepts the field and refuses a misspelt one.
func TestAnnotation_U4_StrictParse(t *testing.T) {
	ok := `{"kinds":[{"kind":"stop","predicates":{"crowd":{"type":"number","annotation":{"description":"riders waiting","synonyms":["load"]}}},` +
		`"annotation":{"description":"a stop","source":"agent:designer"}}]}`
	doc, err := ParseOntologyChange(ok)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Kinds[0].Annotation.Description != "a stop" || doc.Kinds[0].Predicates["crowd"].Annotation.Synonyms[0] != "load" {
		t.Fatalf("parsed %+v", doc.Kinds[0])
	}
	for _, bad := range []string{
		`{"kinds":[{"kind":"stop","predicates":{},"annotation":{"descripton":"typo"}}]}`,
		`{"kinds":[{"kind":"stop","predicates":{"x":{"type":"text","annotation":{"synonym":["a"]}}}}]}`,
	} {
		if _, err := ParseOntologyChange(bad); err == nil {
			t.Fatalf("a misspelt annotation field passed: %s", bad)
		}
	}
}

// oldKindSpec is KindSpec as a binary built before annotations has it.
type oldKindSpec struct {
	Kind       string                     `json:"kind"`
	Table      bool                       `json:"table,omitempty"`
	Predicates map[string]json.RawMessage `json:"predicates"`
}

// U5: stored rows are read leniently (internal/ontology readRows uses
// json.Unmarshal), so a binary without the field loads an annotated row and
// ignores the annotation.
func TestAnnotation_U5_StoredRowsLoadWithoutTheField(t *testing.T) {
	raw, err := json.Marshal(annKinds(approved("a stop"), approved("riders")))
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		Kinds []oldKindSpec `json:"kinds"`
	}
	if err := json.Unmarshal(raw, &old); err != nil || len(old.Kinds) != 1 || old.Kinds[0].Kind != "stop" {
		t.Fatalf("an older reader: %+v %v", old, err)
	}
	// And this binary round-trips it.
	var back OntologyDoc
	if err := json.Unmarshal(raw, &back); err != nil || !annotationEqual(back.Kinds[0].Annotation, approved("a stop")) {
		t.Fatalf("round trip %+v %v", back.Kinds, err)
	}
}

// U6: the rollback risk of D4, pinned. Overlay replaces a kind whole, so a
// change written without the annotation (as an older binary writes it) drops
// the stored annotation.
func TestOntologyDoc_OverlayDropsAnUnrestatedAnnotation(t *testing.T) {
	base := annKinds(approved("a stop"), approved("riders"))
	change := OntologyDoc{Kinds: []KindSpec{{Kind: "stop", Table: true, Predicates: map[string]ValueSpec{
		"crowd": {Type: "number"}, "zone": {Type: "text"}}}}}
	got := base.Overlay(change)
	if got.Kinds[0].Annotation != nil || got.Kinds[0].Predicates["crowd"].Annotation != nil {
		t.Fatalf("overlay kept the annotation: %+v", got.Kinds[0])
	}
}

func TestAnnotation_LimitsAndPlainText(t *testing.T) {
	l := AnnotationLimits{MaxDescription: 10, MaxSynonyms: 2, MaxSynonymLength: 5}
	for name, a := range map[string]*Annotation{
		"long description": {Description: "eleven char"},
		"control":          {Description: "a\x07b"},
		"too many":         {Synonyms: []string{"a", "b", "c"}},
		"long synonym":     {Synonyms: []string{"sixsix"}},
		"empty synonym":    {Synonyms: []string{" "}},
		"duplicate":        {Synonyms: []string{"Load", "load"}},
		"unapproved time":  {ApprovedAt: &time.Time{}},
	} {
		if err := a.Validate("kind k", l); !errors.Is(err, ErrAnnotationRefused) {
			t.Fatalf("%s: got %v", name, err)
		}
	}
	if err := (&Annotation{Description: "two\nlines", Synonyms: []string{"a", "b"}}).Validate("kind k", l); err != nil {
		t.Fatalf("a valid annotation: %v", err)
	}
	if err := ValidateAnnotations(annKinds(nil, &Annotation{Description: strings.Repeat("x", DefaultAnnotationMaxDescription+1)}), AnnotationLimits{}); err == nil {
		t.Fatal("the default description limit did not apply")
	}
	if (*Annotation)(nil).Approved() || (&Annotation{}).Approved() || !approved("x").Approved() {
		t.Fatal("Approved")
	}
	// The table fingerprint input ignores annotations.
	k := annKinds(approved("a"), approved("b")).Kinds[0]
	if u := k.Unannotated(); u.Annotation != nil || u.Predicates["crowd"].Annotation != nil || k.Predicates["crowd"].Annotation == nil {
		t.Fatal("Unannotated")
	}
}
