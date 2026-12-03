package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// ENG-3232: the object read's literal rule, exported for plugins that build a
// condition from typed input. Each case is one branch of the rule.
func TestCheckObjectCondition(t *testing.T) {
	num := StatementValue{Type: "number", Number: 3}
	date := StatementValue{Type: "date", Date: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
	text := StatementValue{Type: "text", Text: "line 3"}
	for name, tc := range map[string]struct {
		typ  string
		c    ObjectCondition
		want string // "" accepts
	}{
		"number eq":               {"number", ObjectCondition{Op: ObjectOpEq, Values: []StatementValue{num}}, ""},
		"date eq":                 {"date", ObjectCondition{Op: ObjectOpEq, Values: []StatementValue{date}}, ""},
		"a text literal for date": {"date", ObjectCondition{Op: ObjectOpEq, Values: []StatementValue{{Type: "text", Text: "2026-11-01"}}}, `a "text" literal for date property "p"`},
		"prefix on a number":      {"number", ObjectCondition{Op: ObjectOpPrefix, Values: []StatementValue{num}}, `operator "prefix" does not apply to number property "p"`},
		"eq on geometry":          {ValueTypeGeometry, ObjectCondition{Op: ObjectOpEq, Values: []StatementValue{{Type: ValueTypeGeometry}}}, `does not apply to geometry`},
		"is_null on geometry":     {ValueTypeGeometry, ObjectCondition{Op: ObjectOpIsNull}, ""},
		"is_null with a value":    {"text", ObjectCondition{Op: ObjectOpIsNull, Values: []StatementValue{text}}, "is_null takes no value"},
		"in with none":            {"text", ObjectCondition{Op: ObjectOpIn}, "in takes 1 to"},
		"eq with two":             {"text", ObjectCondition{Op: ObjectOpEq, Values: []StatementValue{text, text}}, "eq takes exactly one value, got 2"},
		"empty prefix":            {"text", ObjectCondition{Op: ObjectOpPrefix, Values: []StatementValue{{Type: "text"}}}, "prefix needs a non-empty value"},
		"blank entity":            {"entity", ObjectCondition{Op: ObjectOpEq, Values: []StatementValue{{Type: "entity", EntityRef: " "}}}, "an empty entity ref"},
		"unknown type":            {"colour", ObjectCondition{Op: ObjectOpEq, Values: []StatementValue{{Type: "colour"}}}, `does not apply to colour property`},
	} {
		err := CheckObjectCondition("p", tc.typ, tc.c)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: refused: %v", name, err)
			}
			continue
		}
		var ce *ObjectConditionError
		if !errors.Is(err, ErrObjectsInvalid) || !errors.As(err, &ce) || !strings.Contains(ce.Reason, tc.want) {
			t.Errorf("%s: got %v, want an invalid-request refusal containing %q", name, err, tc.want)
		}
	}
}
