package app

import (
	"context"
	"errors"
	"log/slog"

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
	// Batch returns the batch a knowledge_commit approval names (its Object):
	// which namespace and set it is about, for a plugin's area-owner resolver
	// (ADR-0142 D18).
	Batch(ctx context.Context, id string) (domain.KnowledgeCommitBatch, error)
}

// The boot-built service is the seam.
var _ KnowledgeBridge = (*knowledgecommit.Service)(nil)

// NewKnowledgeBridge builds the knowledge-commit bridge exactly as boot does
// (newKnowledgeBridge) and registers its knowledge_commit handler on hub. It is
// exported for premium's tests, which cannot boot a kernel; a plugin in a
// running kernel uses KernelServices.KnowledgeBridge, never a second bridge
// (one hub has one knowledge_commit handler). evidence may be nil: every
// citation is then refused (fail closed).
func NewKnowledgeBridge(store domain.KnowledgeStore, kinds domain.KindSource, a domain.Authorizer, hub *domain.AddressedHub,
	evidence domain.EvidenceStore) (KnowledgeBridge, error) {
	if hub == nil {
		return nil, errors.New("app.NewKnowledgeBridge: an approval hub is required")
	}
	var ev knowledgecommit.EvidenceReader
	if evidence != nil {
		ev = evidence
	}
	return newKnowledgeBridge(store, kinds, a, hub, nil, ev)
}

// newKnowledgeBridge is the one construction of the bridge (boot and
// NewKnowledgeBridge). A nil evidence reader leaves the bridge refusing every
// citation; callers pass nil, never a typed-nil store.
func newKnowledgeBridge(store domain.KnowledgeStore, kinds domain.KindSource, a domain.Authorizer, hub knowledgecommit.Hub,
	links knowledgecommit.LinkWriter, evidence knowledgecommit.EvidenceReader) (*knowledgecommit.Service, error) {
	var opts []knowledgecommit.Option
	if evidence != nil {
		opts = append(opts, knowledgecommit.WithEvidence(evidence))
	}
	return knowledgecommit.New(store, kinds, a, hub, links, slog.Default(), opts...)
}
