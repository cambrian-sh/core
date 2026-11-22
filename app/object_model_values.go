package app

import (
	"fmt"

	"github.com/cambrian-sh/core/domain"
)

// SetObjectModelValueSource installs the source of the model values object
// reads carry (ADR-0165 D13, ENG-2637): the kernel calls it inside every object
// read after the access fence (authz.ModelValuedObjects), so the operator plane,
// the agent tools, company_records and the rule resolver all see a model use's
// recorded answer on the object it is about. Tier-1 replace-one, the
// SetRuleEvaluator pattern: two sources could disagree about what a use
// answered, and there would be no way to say which answer held. Unset, the
// kernel keeps domain.NoObjectModelValues. The source may be registered before
// its backing store exists (Register runs before Build); it is called only at
// request time.
func (r *Registry) SetObjectModelValueSource(owner string, src domain.ObjectModelValueSource) error {
	if src == nil {
		return fmt.Errorf("plugin %q: a nil model-value source cannot be registered", owner)
	}
	if r.modelValues != nil {
		return fmt.Errorf("model-value source already registered by plugin %q; %q cannot also own it", r.modelValuesOwner, owner)
	}
	r.modelValues = src
	r.modelValuesOwner = owner
	return nil
}
