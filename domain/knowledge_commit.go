package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The knowledge commit bridge (T-20261107-knowledge-substrate-extensions-for-case;
// investigation 2026-11-07 §7 gap 2).
//
// A proposal is stored FIRST as a candidate item asserted by its proposer (an agent
// or app acting for a person); an approval of kind ApprovalKindKnowledgeCommit
// names that candidate in its Object (approval Args are not persisted, so the
// candidate is what survives a restart). When an eligible approver approves, the
// kernel handler writes the COMMITTED item: same kind, entity, values and validity,
// AssertedBy = the approver the hub authenticated (never a caller-supplied value),
// SourceRef = KnowledgeCommitSourceRefPrefix + approval id (deterministic, so a
// re-run handler is a replay, not a second commit). Deny and expiry write nothing.
//
// Nothing here knows what a "decision" is: the kind, its predicates, its lifecycle
// and who may commit it are all data (KindSpec, the approvals config).

// ApprovalKindKnowledgeCommit is the approval kind (and default action class) of a
// knowledge commit. KindSpec.CommitClass may route a kind under its own class.
const ApprovalKindKnowledgeCommit = "knowledge_commit"

// KnowledgeCommitSourceRefPrefix marks an item the knowledge_commit handler wrote.
// Kernel-reserved: the plugin seam refuses it (authz.DesignatedActorGuard) and the
// proposal path never produces it, so DesignatedActors.ApprovedViaCommit admits only
// genuinely approved commits.
const KnowledgeCommitSourceRefPrefix = "knowledge_commit:"

// KnowledgeProposalSourceRefPrefix marks a candidate written by the proposal path.
const KnowledgeProposalSourceRefPrefix = "knowledge_proposal:"

// IsKnowledgeCommitRef reports whether a SourceRef is a kernel commit marker.
func IsKnowledgeCommitRef(sourceRef string) bool {
	return strings.HasPrefix(sourceRef, KnowledgeCommitSourceRefPrefix)
}

// ApproverActor renders an approval's ResolvedBy (ApproverLabel: a person by bare
// id, any other principal as kind:id) as a knowledge actor id in PrincipalRef.String
// form ("user:alice"). "" for an empty label and for a standing-approval marker
// ("standing:<id>"), which names a grant, not the person who answered.
func ApproverActor(resolvedBy string) string {
	switch {
	case resolvedBy == "", strings.HasPrefix(resolvedBy, "standing:"):
		return ""
	case strings.Contains(resolvedBy, ":"):
		return resolvedBy
	}
	return UserPrincipal(resolvedBy).String()
}

// Batch commit (ADR-0166 D3, owner decision 2026-11-20): a drafted knowledge set
// is confirmed in ONE review. The reviewer marks each candidate keep, fix (with
// amended values) or reject; that is one hub approval of kind
// ApprovalKindKnowledgeCommit whose Object names the batch, and the handler
// applies every decision atomically — all committed items or none.

// KnowledgeBatchIDPrefix marks an approval Object that names a batch, not a
// single candidate.
const KnowledgeBatchIDPrefix = "kcb_"

// KnowledgeCommitAction is one candidate's decision in a batch review.
type KnowledgeCommitAction string

// The review decisions.
const (
	KnowledgeCommitKeep   KnowledgeCommitAction = "keep"
	KnowledgeCommitFix    KnowledgeCommitAction = "fix"
	KnowledgeCommitReject KnowledgeCommitAction = "reject"
)

// Valid reports whether a is one of the three decisions.
func (a KnowledgeCommitAction) Valid() bool {
	return a == KnowledgeCommitKeep || a == KnowledgeCommitFix || a == KnowledgeCommitReject
}

// KnowledgeCommitDecision is one candidate's decision. A fix carries the
// reviewer's amended values (and, when set, amended citations); the committed
// item is the amended candidate, marked "fixed" in its source ref.
type KnowledgeCommitDecision struct {
	Candidate KnowledgeItemID       `json:"candidate"`
	Action    KnowledgeCommitAction `json:"action"`
	Values    []StatementValue      `json:"values,omitempty"`
	Citations []Citation            `json:"citations,omitempty"`
	// Set are values the commit writes over the committed item's values
	// (replacing a value of the same predicate), for any action: the state a
	// kept or fixed candidate commits as, an annotation (ADR-0166 D3: a fix is
	// recorded as "fixed"). A reject that carries Set is committed too, as a
	// recorded rejection (its source ref ends ":rejected"); a reject without Set
	// commits nothing. What the values mean is the kind's data, not the bridge's.
	Set []StatementValue `json:"set,omitempty"`
	// Through are values of a state the item passes through first: the commit
	// writes them over the candidate's values as one committed item, then the
	// decision's item just after it, in the same transaction. A kind whose
	// lifecycle reopens a decided item only through an intermediate state (a
	// changed row returns to review, ADR-0166 D6 and U2) is decided in one
	// review this way (ENG-2619). Only a decision that commits an item carries
	// Through; what the values mean is the kind's data, not the bridge's.
	Through []StatementValue `json:"through,omitempty"`
}

// OverlayValues is base with every value of set written over it: a value of
// set replaces base's value of the same predicate in place, the others are
// appended in set's order.
func OverlayValues(base, set []StatementValue) []StatementValue {
	out := append([]StatementValue(nil), base...)
	for _, v := range set {
		replaced := false
		for i := range out {
			if out[i].Predicate == v.Predicate {
				out[i], replaced = v, true
				break
			}
		}
		if !replaced {
			out = append(out, v)
		}
	}
	return out
}

// Batch states.
const (
	KnowledgeBatchPending = "pending"
	KnowledgeBatchApplied = "applied"
	KnowledgeBatchFailed  = "failed"
)

// KnowledgeCommitBatch is one review of one knowledge set, recorded before its
// approval is raised (approval arguments are not persisted, so the batch is
// what the handler reads after a restart).
type KnowledgeCommitBatch struct {
	ID          string
	NamespaceID string
	// SetID names the knowledge set under review; one review of a set may be
	// pending at a time.
	SetID     string
	Decisions []KnowledgeCommitDecision
	// ClassificationFloor is added to every committed item's classification
	// (narrow-only: more tags never widen who may read).
	ClassificationFloor []string
	RequestedBy         string
	ApprovalID          string
	State               string
	Detail              string
}

// ErrKnowledgeBatchPending refuses a second review of a set whose review is
// pending.
var ErrKnowledgeBatchPending = errors.New("a review of this knowledge set is pending")

// KnowledgeBatchPendingError names the pending review.
type KnowledgeBatchPendingError struct {
	Pending KnowledgeCommitBatch
}

func (e *KnowledgeBatchPendingError) Error() string {
	ref := e.Pending.ApprovalID
	if ref == "" {
		ref = "batch " + e.Pending.ID
	}
	return fmt.Sprintf("%v: set %q (%s)", ErrKnowledgeBatchPending, e.Pending.SetID, ref)
}

func (e *KnowledgeBatchPendingError) Unwrap() error { return ErrKnowledgeBatchPending }

// ErrKnowledgeSetReviewed refuses a review of a candidate an applied review of
// the same set already decided: nothing is committed twice.
var ErrKnowledgeSetReviewed = errors.New("this knowledge set was already reviewed")

// KnowledgeSetReviewedError names the applied review that decided Candidate,
// and who answered it when (from its approval; empty when unknown).
type KnowledgeSetReviewedError struct {
	Candidate  KnowledgeItemID
	Batch      KnowledgeCommitBatch
	ReviewedBy string
	ReviewedAt time.Time
}

func (e *KnowledgeSetReviewedError) Error() string {
	who := e.ReviewedBy
	if who == "" {
		who = "an approver"
	}
	when := ""
	if !e.ReviewedAt.IsZero() {
		when = " at " + e.ReviewedAt.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("%v: set %q, candidate %s, reviewed by %s%s (approval %s)",
		ErrKnowledgeSetReviewed, e.Batch.SetID, e.Candidate, who, when, e.Batch.ApprovalID)
}

func (e *KnowledgeSetReviewedError) Unwrap() error { return ErrKnowledgeSetReviewed }

// KnowledgeBatchStore is what the knowledge-commit bridge needs to commit a
// batch: the batch records and an all-or-nothing write of several items.
type KnowledgeBatchStore interface {
	// OpenBatch records b as its set's pending review. When a review of the
	// set is already pending it writes nothing and returns a
	// *KnowledgeBatchPendingError naming it.
	OpenBatch(ctx context.Context, b KnowledgeCommitBatch) error
	// SetBatchApproval records the approval raised for a pending batch.
	SetBatchApproval(ctx context.Context, id, approvalID string) error
	// GetBatch returns one batch.
	GetBatch(ctx context.Context, id string) (*KnowledgeCommitBatch, error)
	// CloseBatch ends a pending batch as applied or failed (detail says why).
	CloseBatch(ctx context.Context, id, state, detail string) error
	// AppliedBatchFor returns the latest applied batch of the set that decided
	// candidate; nil (and no error) when none did.
	AppliedBatchFor(ctx context.Context, namespaceID, setID string, candidate KnowledgeItemID) (*KnowledgeCommitBatch, error)
	// PutItems writes items as PutItem would, in ONE transaction: every item
	// or none. Replays (an item whose source ref is stored) write nothing.
	PutItems(ctx context.Context, items []KnowledgeItem) ([]KnowledgeItemID, error)
}
