package app

import (
	"context"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/knowledgecommit"
)

// The knowledge-commit bridge as a plugin seam (ADR-0166 D2, D3, ENG-2585).
//
// The kernel builds ONE knowledgecommit.Service at boot (buildPluginSeams): it
// stamps every candidate with its proposer and every commit with the approver
// the hub authenticated, and its knowledge_commit handler is registered on the
// hub there. A plugin that drafts knowledge (premium domainknowledge) proposes
// candidates with span citations through it, and a plugin that serves a review
// submits one review per knowledge set through it. The plugin gets that same
// service, never a second bridge (AGENTS.md §4.3).
//
// The types are aliases of the bridge's own, as OperatorMethodRole is of the
// operator's: premium cannot import internal/, and a copied type would restate
// the bridge's shape (AGENTS.md §3.1).

// KnowledgeProposal is one proposed candidate item (kind, entity, values,
// validity, evidence, span citations, a classification hint, an idempotency key).
type KnowledgeProposal = knowledgecommit.Proposal

// KnowledgeProposalResult is the candidate a proposal wrote or replayed, and the
// approval when a commit was requested.
type KnowledgeProposalResult = knowledgecommit.Result

// KnowledgeBatchReview is one review of one knowledge set: keep, fix (with the
// reviewer's amended values and citations) or reject per candidate, plus the
// classification floor every committed item gets.
type KnowledgeBatchReview = knowledgecommit.BatchReview

// ErrKnowledgeNotProposable marks a refusal the caller can show a person (an
// unreadable or unknown candidate, a kind that takes no proposals, a malformed
// review). A second review of a set whose review is pending is refused with a
// *domain.KnowledgeBatchPendingError naming the pending one.
var ErrKnowledgeNotProposable = knowledgecommit.ErrNotProposable

// KnowledgeBridge is the bridge's plugin-facing method set. Each call takes the
// principal it acts as: the proposer (an agent or source principal) for
// Propose, the person submitting the review for RequestBatchCommit; forPerson
// is the person the work is for (the approval's beneficiary). The approval is
// answered on the hub; only a person's answer commits.
type KnowledgeBridge interface {
	Propose(ctx context.Context, by, forPerson domain.PrincipalRef, p KnowledgeProposal, commit bool, reason string) (KnowledgeProposalResult, error)
	RequestBatchCommit(ctx context.Context, by, forPerson domain.PrincipalRef, r KnowledgeBatchReview, reason string) (domain.ApprovalItem, error)
}

// The boot-built service is the seam.
var _ KnowledgeBridge = (*knowledgecommit.Service)(nil)
