package objects

import (
	"errors"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ENG-3232: the read's validator and the exported literal rule
// (domain.CheckObjectCondition) are one rule. Every operator against every
// property type, with a literal of every type, is refused by validate exactly
// when the exported rule refuses it, in a where condition and in a link
// filter's condition alike. A plugin that checks a condition with the
// exported rule therefore never accepts what the read refuses.
func TestValidate_ConditionsFollowTheExportedRule(t *testing.T) {
	kinds, rels := planKinds(t)
	props := map[string]string{"status": "text", "total": "number", "due_date": "date", "customer": "entity"}
	lits := []domain.StatementValue{tv("x"), {Type: "text"}, nv(3), dv(2026, 11, 1),
		{Type: "entity", EntityRef: "customer:1"}, {Type: "entity", EntityRef: " "}}
	ops := []string{domain.ObjectOpEq, domain.ObjectOpNe, domain.ObjectOpLt, domain.ObjectOpLe, domain.ObjectOpGt, domain.ObjectOpGe,
		domain.ObjectOpIn, domain.ObjectOpPrefix, domain.ObjectOpIsNull, "like"}
	checked := 0
	for prop, typ := range props {
		for _, op := range ops {
			for _, values := range [][]domain.StatementValue{nil, {lits[0]}, {lits[1]}, {lits[2]}, {lits[3]}, {lits[4]}, {lits[5]}, {lits[2], lits[2]}} {
				c := domain.ObjectCondition{Property: prop, Op: op, Values: values}
				ruleErr := domain.CheckObjectCondition(prop, typ, c)
				_, readErr := validate(domain.ObjectsQuery{Kind: "order", Where: []domain.ObjectCondition{c}}, kinds, rels)
				if (ruleErr == nil) != (readErr == nil) {
					t.Fatalf("%s %s %v: the exported rule says %v, the read says %v", prop, op, values, ruleErr, readErr)
				}
				if readErr != nil && !errors.Is(readErr, domain.ErrObjectsInvalid) {
					t.Fatalf("%s %s %v: %v is not an invalid-request refusal", prop, op, values, readErr)
				}
				checked++
			}
		}
	}
	// The same rule inside a link filter's condition.
	link := domain.ObjectCondition{Property: "segment", Op: domain.ObjectOpEq, Values: []domain.StatementValue{nv(1)}}
	_, readErr := validate(domain.ObjectsQuery{Kind: "order", Links: []domain.ObjectLinkFilter{{Path: []string{"placed_by"}, Where: link}}}, kinds, rels)
	if ruleErr := domain.CheckObjectCondition("segment", "text", link); ruleErr == nil || readErr == nil {
		t.Fatalf("a number literal on a text property behind a link: rule %v, read %v", ruleErr, readErr)
	}
	if checked < 300 {
		t.Fatalf("only %d combinations checked", checked)
	}
}
