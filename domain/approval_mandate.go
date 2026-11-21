package domain

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Standing authorization as a business mandate (ADR-0169 D3, D13: the
// standing-authorization mandate fields on the existing hub).
//
// A mandate is a standing approval that carries an ActionMandate: the
// accountable owner, the permitted action type, the resource scope, recipient
// and payload restrictions, a frequency limit and an aggregate limit,
// preconditions, validity and a version. It never pre-approves a hub request
// (matchStanding skips it); the executor uses it only through ReserveMandate,
// which checks the mandate and reserves against its limits atomically with
// revocation: a retry of the same logical action (the same action key)
// reserves once, a revocation stops new reservations and leaves those already
// made (in-flight dispatches complete and are recorded), and every
// reservation records the mandate version it was made under.
//
// Only a person grants or changes a mandate (GrantMandate): its accountable
// owner or an operator. An agent can never widen a mandate — any attempt is
// refused and logged.

// ActionMandateClass is the action class of mandate standing approvals.
const ActionMandateClass = "action_mandate"

// ActionMandate is the business mandate of a standing authorization.
type ActionMandate struct {
	// AccountableOwner is the person answerable for what runs under it.
	AccountableOwner PrincipalRef `json:"accountable_owner"`
	// ActionType is the permitted declaration "<id>@<version>".
	ActionType string `json:"action_type"`
	// TargetKinds and TargetRecords are the resource scope: a use's target
	// must be of a listed kind or be a listed record. At least one is set.
	TargetKinds   []string `json:"target_kinds,omitempty"`
	TargetRecords []string `json:"target_records,omitempty"`
	// Recipients restricts who an action may address; a use naming any other
	// is outside the mandate. Empty: the action may name no recipient.
	Recipients []string `json:"recipients,omitempty"`
	// Parameters restricts payload parameters: a listed parameter must take
	// one of its listed values. Unlisted parameters are not restricted.
	Parameters map[string][]string `json:"parameters,omitempty"`
	// MaxCostPerAction caps one action's cost (0 = no per-action cap).
	MaxCostPerAction float64 `json:"max_cost_per_action,omitempty"`
	// Currency is the currency of every cost and limit.
	Currency string `json:"currency,omitempty"`
	// MaxPerWindow actions per Window (0 = no frequency limit).
	MaxPerWindow int           `json:"max_per_window,omitempty"`
	Window       time.Duration `json:"window,omitempty"`
	// AggregateLimit caps the summed cost of every reservation under the
	// mandate (0 = no aggregate limit).
	AggregateLimit float64 `json:"aggregate_limit,omitempty"`
	// Preconditions are ADR-0163 rule ids that must hold before each dispatch,
	// on top of the action type's own.
	Preconditions []string `json:"preconditions,omitempty"`
	// ValidFrom: no reservation before it. The standing approval's ExpiresAt
	// is the end of validity.
	ValidFrom time.Time `json:"valid_from,omitempty"`
	// Version increases with every change (GrantMandate sets it).
	Version int `json:"version"`
}

// ErrMandateInvalid marks a mandate Validate refuses.
var ErrMandateInvalid = errors.New("action mandate invalid")

// Validate refuses a mandate with no accountable person, no action type, no
// resource scope or no bound on its use.
func (m ActionMandate) Validate() error {
	bad := func(why string) error { return fmt.Errorf("%w: %s", ErrMandateInvalid, why) }
	switch {
	case m.AccountableOwner.Kind != PrincipalUser || strings.TrimSpace(m.AccountableOwner.ID) == "":
		return bad("the accountable owner must be a person")
	case strings.TrimSpace(m.ActionType) == "":
		return bad("action_type is required")
	case len(m.TargetKinds) == 0 && len(m.TargetRecords) == 0:
		return bad("a resource scope (target kinds or records) is required")
	case m.MaxPerWindow < 0 || m.AggregateLimit < 0 || m.MaxCostPerAction < 0:
		return bad("limits cannot be negative")
	case m.MaxPerWindow > 0 && m.Window <= 0:
		return bad("a frequency limit needs its window")
	case m.MaxPerWindow == 0 && m.AggregateLimit == 0:
		return bad("a standing authorization is bounded: set a frequency or an aggregate limit")
	case (m.AggregateLimit > 0 || m.MaxCostPerAction > 0) && strings.TrimSpace(m.Currency) == "":
		return bad("a cost limit needs its currency")
	}
	return nil
}

// MandateUse is one action asking to run under a mandate.
type MandateUse struct {
	// ActionKey is the action's deterministic key: the logical action. A
	// retry carries the same key and reserves once.
	ActionKey    string
	ActionType   string
	TargetKind   string
	TargetRecord string
	Recipients   []string
	// Parameters are the payload's top-level scalar parameters as text.
	Parameters map[string]string
	Cost       float64
	Currency   string
	// At is when the reservation is made (the hub's clock).
	At time.Time
}

// Refusals of a mandate use. All wrap ErrMandateRefused.
var (
	ErrMandateRefused = errors.New("standing authorization refused (ADR-0169 D3)")
	// ErrMandateOutOfScope: the use is outside the mandate's type, scope,
	// recipients, parameters or per-action cost.
	ErrMandateOutOfScope = fmt.Errorf("%w: outside the mandate", ErrMandateRefused)
	// ErrMandateInactive: revoked, expired or not yet valid.
	ErrMandateInactive = fmt.Errorf("%w: the mandate is not in force", ErrMandateRefused)
	// ErrMandateLimit: the frequency or aggregate limit would be exceeded.
	ErrMandateLimit = fmt.Errorf("%w: the mandate's limit would be exceeded", ErrMandateRefused)
	// ErrMandateKeyReused: the action key was reserved with another cost.
	ErrMandateKeyReused = fmt.Errorf("%w: the action key was reserved with different values", ErrMandateRefused)
	// ErrMandateNotAMandate: the standing approval carries no mandate.
	ErrMandateNotAMandate = fmt.Errorf("%w: not a mandate", ErrMandateRefused)
	// ErrMandateGrantRefused: the granter may not grant or change it (an
	// agent never may).
	ErrMandateGrantRefused = fmt.Errorf("%w: grant refused", ErrMandateRefused)
)

// Permits reports whether u is inside the mandate's type, scope, recipients,
// parameters and per-action cost. Limits and validity are the store's
// (ReserveStanding), checked under the reservation lock.
func (m ActionMandate) Permits(u MandateUse) error {
	out := func(why string) error { return fmt.Errorf("%w: %s", ErrMandateOutOfScope, why) }
	if u.ActionType != m.ActionType {
		return out(fmt.Sprintf("action type %s is not %s", u.ActionType, m.ActionType))
	}
	if !slices.Contains(m.TargetKinds, u.TargetKind) && !slices.Contains(m.TargetRecords, u.TargetRecord) {
		return out(fmt.Sprintf("target %s (%s) is outside the resource scope", u.TargetRecord, u.TargetKind))
	}
	for _, r := range u.Recipients {
		if !slices.Contains(m.Recipients, r) {
			return out(fmt.Sprintf("recipient %s is not permitted", r))
		}
	}
	for name, allowed := range m.Parameters {
		v, ok := u.Parameters[name]
		if !ok || !slices.Contains(allowed, v) {
			return out(fmt.Sprintf("parameter %s=%q is not permitted", name, v))
		}
	}
	if u.Cost < 0 {
		return out("negative cost")
	}
	if u.Cost != 0 && u.Currency != m.Currency {
		return out(fmt.Sprintf("cost currency %q is not %q", u.Currency, m.Currency))
	}
	if m.MaxCostPerAction > 0 && u.Cost > m.MaxCostPerAction {
		return out(fmt.Sprintf("cost %g exceeds the per-action cap %g", u.Cost, m.MaxCostPerAction))
	}
	return nil
}

// StandingReservation is one action's reservation under a mandate.
type StandingReservation struct {
	StandingID     string
	ActionKey      string
	MandateVersion int
	Cost           float64
	Currency       string
	ReservedAt     time.Time
	// Preconditions are the mandate's preconditions at that version.
	Preconditions []string
}

// CheckMandateReservation applies, for a store, the decision of one
// reservation: s is the standing approval read under the store's lock, prior
// the existing reservation for u.ActionKey (nil = none), count the
// reservations inside the frequency window ending at u.At, total the summed
// cost of every reservation. It returns the reservation to keep (prior on a
// retry) and whether it is new.
func CheckMandateReservation(s StandingApproval, prior *StandingReservation, count int, total float64, u MandateUse) (StandingReservation, bool, error) {
	if s.Mandate == nil {
		return StandingReservation{}, false, ErrMandateNotAMandate
	}
	m := *s.Mandate
	if prior != nil {
		// The same logical action: it reserved once already, whatever happened
		// to the mandate since (an in-flight action completes).
		if prior.Cost != u.Cost || prior.Currency != u.Currency {
			return StandingReservation{}, false, fmt.Errorf("%w: %s", ErrMandateKeyReused, u.ActionKey)
		}
		return *prior, false, nil
	}
	if strings.TrimSpace(u.ActionKey) == "" {
		return StandingReservation{}, false, fmt.Errorf("%w: an action key is required", ErrMandateOutOfScope)
	}
	switch {
	case !s.RevokedAt.IsZero():
		return StandingReservation{}, false, fmt.Errorf("%w: revoked at %s by %s", ErrMandateInactive, s.RevokedAt.UTC().Format(time.RFC3339), s.RevokedBy)
	case !s.ExpiresAt.IsZero() && !u.At.Before(s.ExpiresAt):
		return StandingReservation{}, false, fmt.Errorf("%w: expired at %s", ErrMandateInactive, s.ExpiresAt.UTC().Format(time.RFC3339))
	case !m.ValidFrom.IsZero() && u.At.Before(m.ValidFrom):
		return StandingReservation{}, false, fmt.Errorf("%w: valid from %s", ErrMandateInactive, m.ValidFrom.UTC().Format(time.RFC3339))
	}
	if err := m.Permits(u); err != nil {
		return StandingReservation{}, false, err
	}
	if m.MaxPerWindow > 0 && count >= m.MaxPerWindow {
		return StandingReservation{}, false, fmt.Errorf("%w: %d actions in %s already", ErrMandateLimit, count, m.Window)
	}
	if m.AggregateLimit > 0 && total+u.Cost > m.AggregateLimit {
		return StandingReservation{}, false, fmt.Errorf("%w: %g reserved of %g, this action costs %g", ErrMandateLimit, total, m.AggregateLimit, u.Cost)
	}
	return StandingReservation{StandingID: s.ID, ActionKey: u.ActionKey, MandateVersion: m.Version, Cost: u.Cost,
		Currency: u.Currency, ReservedAt: u.At, Preconditions: append([]string(nil), m.Preconditions...)}, true, nil
}

// MandateGrant is a person granting or changing a mandate.
type MandateGrant struct {
	// Scope names the mandate among the owner's mandates for the same action
	// type ("supplier-expedites"); with the class and action type it keys it.
	Scope   string
	Mandate ActionMandate
	// Beneficiary is the person the actions are for ("" = the owner).
	Beneficiary PrincipalRef
	// ExpiresAt ends validity (zero = until revoked).
	ExpiresAt time.Time
	Reason    string
}

// MandateID is the deterministic id of a mandate.
func MandateID(actionType, scope string) string {
	return StandingApprovalID(ActionMandateClass, "action-type/"+actionType, scope)
}

// GrantMandate records or changes a mandate. Only a person may: the mandate's
// accountable owner or an operator. An agent is refused and the attempt
// logged, whatever it asks for (it can never widen a mandate). A change keeps
// the reservations already made and raises the version.
func (h *AddressedHub) GrantMandate(ctx context.Context, g MandateGrant, by Approver) (StandingApproval, error) {
	refuse := func(why string) (StandingApproval, error) {
		h.logger.Warn("approvals: mandate grant refused", "event", "approval_mandate_refused",
			"by", by.Principal.String(), "action_type", g.Mandate.ActionType, "scope", g.Scope, "why", why)
		return StandingApproval{}, fmt.Errorf("%w: %s", ErrMandateGrantRefused, why)
	}
	if by.Principal.Kind != PrincipalUser || by.Principal.ID == "" {
		return refuse("only a person grants or changes a standing authorization; an agent never widens one")
	}
	if !SamePerson(by.Principal, g.Mandate.AccountableOwner) && !by.HasRole(ApprovalRoleOperator) {
		return refuse("only the accountable owner or an operator grants this standing authorization")
	}
	if strings.TrimSpace(g.Scope) == "" {
		return refuse("scope is required")
	}
	if err := g.Mandate.Validate(); err != nil {
		return StandingApproval{}, err
	}
	id := MandateID(g.Mandate.ActionType, g.Scope)
	m := g.Mandate
	m.Version = 1
	if prev, err := h.store.GetStanding(ctx, id); err == nil && prev.Mandate != nil {
		m.Version = prev.Mandate.Version + 1
	} else if err != nil && !errors.Is(err, ErrStandingNotFound) {
		return StandingApproval{}, fmt.Errorf("approvals: grant mandate: %w", err)
	}
	ben := g.Beneficiary
	if ben.IsZero() {
		ben = m.AccountableOwner
	}
	s := StandingApproval{
		ID: id, ActionClass: ActionMandateClass, Resource: "action-type/" + m.ActionType, Scope: g.Scope,
		Beneficiary: ben, GrantedBy: Approver{Principal: by.Principal, Roles: append([]string(nil), by.Roles...)},
		GrantedAt: h.now(), ExpiresAt: g.ExpiresAt, Reason: g.Reason, Mandate: &m,
	}
	if err := h.store.PutStanding(ctx, s); err != nil {
		return StandingApproval{}, fmt.Errorf("approvals: grant mandate: %w", err)
	}
	h.logger.Info("approvals: mandate granted", "event", "approval_mandate_granted", "standing", id,
		"action_type", m.ActionType, "version", m.Version, "by", by.Principal.String(), "owner", m.AccountableOwner.String())
	return s, nil
}

// ReserveMandate reserves one action under mandate id at the hub's clock
// (ADR-0169 D3): the use must be inside the mandate, the mandate in force and
// its limits not exceeded; a retry of the same action key returns the first
// reservation and consumes nothing more.
func (h *AddressedHub) ReserveMandate(ctx context.Context, id string, u MandateUse) (StandingReservation, error) {
	u.At = h.now()
	r, err := h.store.ReserveStanding(ctx, id, u)
	if err != nil {
		h.logger.Info("approvals: mandate reservation refused", "event", "approval_mandate_reservation_refused",
			"standing", id, "action", u.ActionKey, "err", err)
		return r, err
	}
	return r, nil
}

// Standing returns one standing approval (a mandate included).
func (h *AddressedHub) Standing(ctx context.Context, id string) (StandingApproval, error) {
	return h.store.GetStanding(ctx, id)
}

func cloneMandate(m *ActionMandate) *ActionMandate {
	if m == nil {
		return nil
	}
	c := *m
	c.TargetKinds = append([]string(nil), m.TargetKinds...)
	c.TargetRecords = append([]string(nil), m.TargetRecords...)
	c.Recipients = append([]string(nil), m.Recipients...)
	c.Preconditions = append([]string(nil), m.Preconditions...)
	if m.Parameters != nil {
		c.Parameters = make(map[string][]string, len(m.Parameters))
		for k, v := range m.Parameters {
			c.Parameters[k] = append([]string(nil), v...)
		}
	}
	return &c
}
