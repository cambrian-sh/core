package domain

import (
	"fmt"
	"strings"
)

// The literal rule of an object read's condition (ADR-0149 D6), exported so
// a plugin that builds a condition from what a person or agent typed checks it
// with the rule the read itself applies, instead of a copy that drifts
// (ENG-3232; premium's study scope checks copied it in ENG-3231, and a scope
// built as text for a date property passed the form, then failed every read).
// internal/objects' validator calls CheckObjectCondition for every where and
// link filter condition, so the two cannot disagree.

// objectOpsByType is which operators apply to which declared value type.
var objectOpsByType = map[string]map[string]bool{
	"number":         opSet(ObjectOpEq, ObjectOpNe, ObjectOpLt, ObjectOpLe, ObjectOpGt, ObjectOpGe, ObjectOpIn, ObjectOpIsNull),
	"date":           opSet(ObjectOpEq, ObjectOpNe, ObjectOpLt, ObjectOpLe, ObjectOpGt, ObjectOpGe, ObjectOpIn, ObjectOpIsNull),
	"text":           opSet(ObjectOpEq, ObjectOpNe, ObjectOpIn, ObjectOpPrefix, ObjectOpIsNull),
	"entity":         opSet(ObjectOpEq, ObjectOpIn, ObjectOpIsNull),
	ValueTypeDecimal: opSet(ObjectOpEq, ObjectOpNe, ObjectOpLt, ObjectOpLe, ObjectOpGt, ObjectOpGe, ObjectOpIn, ObjectOpIsNull),
	// No spatial predicates in core reads (ADR-0175 D7): a shape is present
	// or not; spatial questions are sandbox methods.
	ValueTypeGeometry: opSet(ObjectOpIsNull),
}

func opSet(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// ObjectConditionError is a condition the literal rule refuses. It wraps
// ErrObjectsInvalid; Reason is the refusal without that prefix, so a caller
// can say where in its own request the condition sits.
type ObjectConditionError struct{ Reason string }

func (e *ObjectConditionError) Error() string { return ErrObjectsInvalid.Error() + ": " + e.Reason }

// Unwrap makes errors.Is(err, ErrObjectsInvalid) hold.
func (e *ObjectConditionError) Unwrap() error { return ErrObjectsInvalid }

// CheckObjectCondition checks condition c on property prop of declared value
// type propType the way an object read does: the operator applies to the
// type, the number of literals fits the operator (none for is_null, 1 to
// ObjectsMaxInValues for in, else exactly one), every literal is of the
// property's type, a prefix is not empty and an entity ref is not blank. It
// does not check that prop is declared or queryable: that is the read's
// lookup against the declarations. A refusal is an *ObjectConditionError.
func CheckObjectCondition(prop, propType string, c ObjectCondition) error {
	refuse := func(format string, a ...any) error {
		return &ObjectConditionError{Reason: fmt.Sprintf(format, a...)}
	}
	if !objectOpsByType[propType][c.Op] {
		return refuse("operator %q does not apply to %s property %q", c.Op, propType, prop)
	}
	switch {
	case c.Op == ObjectOpIsNull:
		if len(c.Values) != 0 {
			return refuse("is_null takes no value")
		}
	case c.Op == ObjectOpIn:
		if len(c.Values) == 0 || len(c.Values) > ObjectsMaxInValues {
			return refuse("in takes 1 to %d values, got %d", ObjectsMaxInValues, len(c.Values))
		}
	case len(c.Values) != 1:
		return refuse("%s takes exactly one value, got %d", c.Op, len(c.Values))
	}
	for _, v := range c.Values {
		if v.Type != propType {
			return refuse("a %q literal for %s property %q", v.Type, propType, prop)
		}
		if c.Op == ObjectOpPrefix && v.Text == "" {
			return refuse("prefix needs a non-empty value")
		}
		if propType == "entity" && strings.TrimSpace(v.EntityRef) == "" {
			return refuse("an empty entity ref")
		}
	}
	return nil
}
