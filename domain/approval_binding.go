package domain

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Approval bound to the exact action (ADR-0169 D3, D13: the approval-binding
// fields on the existing hub).
//
// A per-action approval authorizes exactly one payload on exactly one target
// record at one version, under one policy version, at one cost, until one
// time. The binding rides on the hub request and is stored with the item; its
// material fields (all but ValidUntil) are part of the item's natural key, so
// a material change is a new approval rather than a reuse of the old answer.
// The executor asks the hub, immediately before dispatch, whether the approval
// still authorizes the payload it is about to send (AuthorizeBound): a payload,
// target version, policy or cost that moved since, or a passed expiry, does not.
//
// The binding also names the objects the payload reveals (Namespace, Subject,
// TargetRecord): the hub lets only an approver who may see them answer or be
// shown the item (ApprovalAccess, the approver fence; ADR-0169 A1). A bound
// approval is answered by a person only — an agent never approves an action.

// ApprovalBinding is what one per-action approval authorizes.
type ApprovalBinding struct {
	// PayloadHash is the hash of the approved payload (premium
	// actions.ApprovalPayload.Hash: action type, subject, resolved target at
	// its version, canonical parameters).
	PayloadHash string `json:"payload_hash"`
	// Namespace and Subject name the object the action is about.
	Namespace string `json:"namespace"`
	Subject   string `json:"subject"`
	// TargetSystem, TargetKind, TargetRecord and TargetVersion are the
	// resolved target record (ADR-0169 D6): the target system's own record at
	// the evidence id of its newest value.
	TargetSystem  string `json:"target_system"`
	TargetKind    string `json:"target_kind"`
	TargetRecord  string `json:"target_record"`
	TargetVersion string `json:"target_version"`
	// PolicyVersion identifies the policy that decided this action needs this
	// approval; a changed policy is a new approval.
	PolicyVersion string `json:"policy_version"`
	// Cost and Currency are the action's cost as approved.
	Cost     float64 `json:"cost"`
	Currency string  `json:"currency,omitempty"`
	// ValidUntil is when the approval stops authorizing a dispatch.
	ValidUntil time.Time `json:"valid_until"`
}

// ErrApprovalBindingInvalid marks a binding Validate refuses.
var ErrApprovalBindingInvalid = errors.New("approval binding invalid")

// Refusals of AuthorizeBound / ApprovalItem.Authorizes. All wrap
// ErrApprovalUnbound, so a caller can stop on any of them.
var (
	// ErrApprovalUnbound: the approval does not authorize this dispatch.
	ErrApprovalUnbound = errors.New("approval does not authorize this action (ADR-0169 D3)")
	// ErrApprovalNotApproved: the item is not (or no longer) approved.
	ErrApprovalNotApproved = fmt.Errorf("%w: not approved", ErrApprovalUnbound)
	// ErrApprovalBindingExpired: the approval's validity passed.
	ErrApprovalBindingExpired = fmt.Errorf("%w: the approval expired", ErrApprovalUnbound)
	// ErrApprovalBindingChanged: payload, target, target version, policy or
	// cost differ from what was approved; a new approval is needed.
	ErrApprovalBindingChanged = fmt.Errorf("%w: what was approved changed", ErrApprovalUnbound)
)

// Validate refuses a binding without its payload hash, objects, target
// version, policy version or validity, or with a negative cost or a cost
// without a currency.
func (b ApprovalBinding) Validate() error {
	for name, v := range map[string]string{
		"payload_hash": b.PayloadHash, "namespace": b.Namespace, "subject": b.Subject,
		"target_system": b.TargetSystem, "target_kind": b.TargetKind, "target_record": b.TargetRecord,
		"target_version": b.TargetVersion, "policy_version": b.PolicyVersion,
	} {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%w: %s is required", ErrApprovalBindingInvalid, name)
		}
	}
	switch {
	case b.Cost < 0:
		return fmt.Errorf("%w: cost is negative", ErrApprovalBindingInvalid)
	case b.Cost != 0 && strings.TrimSpace(b.Currency) == "":
		return fmt.Errorf("%w: a cost needs its currency", ErrApprovalBindingInvalid)
	case b.ValidUntil.IsZero():
		return fmt.Errorf("%w: valid_until is required", ErrApprovalBindingInvalid)
	}
	return nil
}

// MaterialKey is the binding without its validity: what makes two approvals
// "the same approval". It enters the item's natural key. ValidUntil stays out
// so a retried request (which computes a fresh validity) joins its pending
// item instead of raising a second one.
func (b ApprovalBinding) MaterialKey() string {
	return strings.Join([]string{
		b.PayloadHash, b.Namespace, b.Subject, b.TargetSystem, b.TargetKind, b.TargetRecord, b.TargetVersion,
		b.PolicyVersion, strconv.FormatFloat(b.Cost, 'g', -1, 64), b.Currency,
	}, "\x1f")
}

// changedFields names the material fields that differ between b and o.
func (b ApprovalBinding) changedFields(o ApprovalBinding) []string {
	var out []string
	add := func(name string, differ bool) {
		if differ {
			out = append(out, name)
		}
	}
	add("payload", b.PayloadHash != o.PayloadHash)
	add("subject", b.Namespace != o.Namespace || b.Subject != o.Subject)
	add("target record", b.TargetSystem != o.TargetSystem || b.TargetKind != o.TargetKind || b.TargetRecord != o.TargetRecord)
	add("target version", b.TargetVersion != o.TargetVersion)
	add("policy version", b.PolicyVersion != o.PolicyVersion)
	add("cost", b.Cost != o.Cost || b.Currency != o.Currency)
	return out
}

func cloneBinding(b *ApprovalBinding) *ApprovalBinding {
	if b == nil {
		return nil
	}
	c := *b
	return &c
}

// Authorizes reports whether the item authorizes a dispatch of want at now:
// a bound, approved item whose validity has not passed and whose material
// binding equals want. want's own ValidUntil is ignored.
func (i ApprovalItem) Authorizes(want ApprovalBinding, now time.Time) error {
	if i.Binding == nil {
		return fmt.Errorf("%w: approval %s is not bound to an action", ErrApprovalUnbound, i.ID)
	}
	if i.State != ApprovalApproved {
		return fmt.Errorf("%w: approval %s is %s", ErrApprovalNotApproved, i.ID, i.State)
	}
	if !now.Before(i.Binding.ValidUntil) {
		return fmt.Errorf("%w: approval %s was valid until %s", ErrApprovalBindingExpired, i.ID, i.Binding.ValidUntil.UTC().Format(time.RFC3339))
	}
	if changed := i.Binding.changedFields(want); len(changed) > 0 {
		return fmt.Errorf("%w: approval %s: %s", ErrApprovalBindingChanged, i.ID, strings.Join(changed, ", "))
	}
	return nil
}

// AuthorizeBound re-reads approval id and reports whether it authorizes a
// dispatch of want now (the hub's clock). The executor calls it immediately
// before dispatch (ADR-0169 D3).
func (h *AddressedHub) AuthorizeBound(ctx context.Context, id string, want ApprovalBinding) (ApprovalItem, error) {
	it, err := h.store.GetApproval(ctx, id)
	if err != nil {
		return it, err
	}
	return it, it.Authorizes(want, h.now())
}

// ApprovalAccess is the approver fence (ADR-0169 A1): whether approver may see
// everything a bound payload reveals. An error is "may not" (fail closed).
type ApprovalAccess interface {
	MaySee(ctx context.Context, approver PrincipalRef, b ApprovalBinding) (bool, error)
}

// ObjectsApprovalAccess is the fence over the fenced object seam: the approver
// may see a payload when, reading as themself, they see its subject and the
// target record holding the target system's value at the bound version. A
// value hidden from them means the version they would see is not the one they
// would approve, so they may not.
func ObjectsApprovalAccess(objects Objects) ApprovalAccess {
	if objects == nil {
		return nil
	}
	return objectsApprovalAccess{objects: objects}
}

type objectsApprovalAccess struct{ objects Objects }

func (a objectsApprovalAccess) MaySee(ctx context.Context, approver PrincipalRef, b ApprovalBinding) (bool, error) {
	if _, err := a.objects.GetObject(ctx, approver, b.Namespace, b.Subject); err != nil {
		if errors.Is(err, ErrObjectNotFound) {
			return false, nil
		}
		return false, err
	}
	target := b.Subject
	if b.TargetRecord != "" {
		target = b.TargetRecord
	}
	v, err := a.objects.GetObject(ctx, approver, b.Namespace, target)
	if err != nil {
		if errors.Is(err, ErrObjectNotFound) {
			return false, nil
		}
		return false, err
	}
	for _, ps := range [][]ObjectProperty{v.Properties, v.Extras} {
		for _, p := range ps {
			if p.Source == b.TargetSystem && p.EvidenceID == b.TargetVersion {
				return true, nil
			}
		}
	}
	return false, nil
}
