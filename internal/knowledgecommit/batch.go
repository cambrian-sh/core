package knowledgecommit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz"
)

// Batch commit (ADR-0166 D3, owner decision 2026-11-20: one review per
// knowledge set, one approval, atomic). A reviewer marks every candidate of a
// set keep, fix or reject and submits once:
//
//   - RequestBatchCommit records the review (domain.KnowledgeCommitBatch) and
//     raises ONE knowledge_commit approval whose Object names the batch. A
//     second review of a set whose review is pending is refused and told
//     which one is pending; a review whose approval was denied or expired
//     frees the set.
//   - Apply (the same knowledge_commit handler) sees the batch prefix and
//     writes every kept or fixed candidate as a committed item asserted by the
//     reviewer the hub authenticated — each with its own source ref naming the
//     approval and the candidate, so each is traceable — in ONE store
//     transaction: all of them or none. A failure ends the batch as failed and
//     leaves the candidates proposed, so nothing is lost and the set can be
//     reviewed again.
//
// Rejected candidates are recorded in the batch; a reject commits nothing
// unless it carries Set values, which make it a recorded rejection. A
// decision's Set values are written over the committed item's values for any
// action (the state the kind's lifecycle commits it as, an annotation).
//
// A decision's Through values are a state the item passes through first: the
// handler commits the candidate with them written over its values, then the
// decision's item asserted one microsecond later, both in the batch's one
// transaction, so the kind's lifecycle sees each step and the history shows
// the passage (ENG-2619: a decided item whose row changed returns to review).
//
// A candidate an applied review of the same set already decided is refused
// with a *domain.KnowledgeSetReviewedError naming that review and who answered
// it when, so nothing is committed twice.

// BatchReview is one review of one knowledge set.
type BatchReview struct {
	NamespaceID string
	SetID       string
	Decisions   []domain.KnowledgeCommitDecision
	// ClassificationFloor is added to every committed item's classification
	// (narrow-only), e.g. the classification the source document carries.
	ClassificationFloor []string
}

func nsOf(ns string) string {
	if ns == "" {
		return "default"
	}
	return ns
}

// RequestBatchCommit records r and raises its one approval for `forPerson`
// (the self rule's subject). Every candidate must be readable by the requester
// and by forPerson, be a proposal of a designated-actor kind in r's
// namespace, and share one commit class (one approval routes one way).
func (s *Service) RequestBatchCommit(ctx context.Context, by, forPerson domain.PrincipalRef, r BatchReview, reason string) (domain.ApprovalItem, error) {
	if s.batches == nil {
		return domain.ApprovalItem{}, fmt.Errorf("%w: the knowledge store has no batch commit", ErrNotProposable)
	}
	if by.IsZero() {
		return domain.ApprovalItem{}, fmt.Errorf("%w: no requester could be established", ErrNotProposable)
	}
	if strings.TrimSpace(r.SetID) == "" || len(r.Decisions) == 0 {
		return domain.ApprovalItem{}, fmt.Errorf("%w: a batch review needs a set id and at least one decision", ErrNotProposable)
	}
	ns := nsOf(r.NamespaceID)
	class := ""
	seen := map[domain.KnowledgeItemID]bool{}
	for i, d := range r.Decisions {
		if !d.Action.Valid() {
			return domain.ApprovalItem{}, fmt.Errorf("%w: decision %d: action %q is not keep, fix or reject", ErrNotProposable, i, d.Action)
		}
		if seen[d.Candidate] {
			return domain.ApprovalItem{}, fmt.Errorf("%w: candidate %s is decided twice", ErrNotProposable, d.Candidate)
		}
		seen[d.Candidate] = true
		cand, spec, err := s.reviewable(ctx, by, forPerson, d.Candidate)
		if err != nil {
			return domain.ApprovalItem{}, err
		}
		if err := s.notReviewed(ctx, ns, r.SetID, d.Candidate); err != nil {
			return domain.ApprovalItem{}, err
		}
		for _, v := range append(append([]domain.StatementValue(nil), d.Set...), d.Through...) {
			if strings.TrimSpace(v.Predicate) == "" {
				return domain.ApprovalItem{}, fmt.Errorf("%w: a set or through value of %s names no predicate", ErrNotProposable, d.Candidate)
			}
		}
		if len(d.Through) > 0 {
			if d.Action == domain.KnowledgeCommitReject && len(d.Set) == 0 {
				return domain.ApprovalItem{}, fmt.Errorf("%w: %s passes through a state but its reject commits nothing", ErrNotProposable, d.Candidate)
			}
			if err := s.kinds.KindsFor(cand.NamespaceID).ValidateValues(cand.Kind, domain.OverlayValues(cand.Values, d.Through)); err != nil {
				return domain.ApprovalItem{}, fmt.Errorf("knowledge batch: the state %s passes through: %w", d.Candidate, err)
			}
		}
		if nsOf(cand.NamespaceID) != ns {
			return domain.ApprovalItem{}, fmt.Errorf("%w: candidate %s is not in namespace %q", ErrNotProposable, d.Candidate, ns)
		}
		c := spec.CommitClass
		if c == "" {
			c = domain.ApprovalKindKnowledgeCommit
		}
		if class != "" && c != class {
			return domain.ApprovalItem{}, fmt.Errorf("%w: candidates of one review route to one approver; %s routes as %q, an earlier one as %q",
				ErrNotProposable, d.Candidate, c, class)
		}
		class = c
		if d.Action == domain.KnowledgeCommitFix {
			if len(d.Values) == 0 {
				return domain.ApprovalItem{}, fmt.Errorf("%w: a fix of %s carries no amended values", ErrNotProposable, d.Candidate)
			}
			if err := s.kinds.KindsFor(cand.NamespaceID).ValidateValues(cand.Kind, domain.OverlayValues(d.Values, d.Set)); err != nil {
				return domain.ApprovalItem{}, fmt.Errorf("knowledge batch: fix of %s: %w", d.Candidate, err)
			}
			for _, cit := range d.Citations {
				if cit.EvidenceID == "" {
					return domain.ApprovalItem{}, fmt.Errorf("%w: a citation of the fix of %s names no evidence", ErrNotProposable, d.Candidate)
				}
				if err := s.citedEvidence(ctx, by, cit.EvidenceID); err != nil {
					return domain.ApprovalItem{}, err
				}
			}
		} else if len(d.Values) > 0 || len(d.Citations) > 0 {
			return domain.ApprovalItem{}, fmt.Errorf("%w: only a fix carries amended values (%s is %s)", ErrNotProposable, d.Candidate, d.Action)
		} else if len(d.Set) > 0 {
			if err := s.kinds.KindsFor(cand.NamespaceID).ValidateValues(cand.Kind, domain.OverlayValues(cand.Values, d.Set)); err != nil {
				return domain.ApprovalItem{}, fmt.Errorf("knowledge batch: %s of %s: %w", d.Action, d.Candidate, err)
			}
		}
	}
	b := domain.KnowledgeCommitBatch{ID: batchID(ns, by, r), NamespaceID: ns, SetID: r.SetID, Decisions: r.Decisions,
		ClassificationFloor: r.ClassificationFloor, RequestedBy: by.String()}
	if err := s.openBatch(ctx, b); err != nil {
		var pe *domain.KnowledgeBatchPendingError
		if errors.As(err, &pe) && pe.Pending.ID == b.ID && pe.Pending.State == domain.KnowledgeBatchPending && pe.Pending.ApprovalID != "" {
			return s.hub.Get(ctx, pe.Pending.ApprovalID) // the same review again: a replay
		}
		return domain.ApprovalItem{}, err
	}
	req := domain.ApprovalRequest{
		Kind:        domain.ApprovalKindKnowledgeCommit,
		ActionClass: class,
		Resource:    "knowledge_set/" + r.SetID,
		Object:      b.ID,
		ToolName:    "knowledge_commit",
		ArgsPreview: previewBatch(b, reason),
		Beneficiary: forPerson,
	}
	if by.Kind == domain.PrincipalAgent {
		req.AgentID = by.ID
	}
	ap, err := s.hub.Raise(ctx, req)
	if err != nil {
		if cerr := s.batches.CloseBatch(ctx, b.ID, domain.KnowledgeBatchFailed, "raise approval: "+err.Error()); cerr != nil {
			s.logger.Warn("knowledge batch: could not end a batch whose approval was not raised", "batch", b.ID, "err", cerr)
		}
		return ap, fmt.Errorf("knowledge batch commit: raise approval: %w", err)
	}
	if err := s.batches.SetBatchApproval(ctx, b.ID, ap.ID); err != nil {
		return ap, fmt.Errorf("knowledge batch %s: record approval %s: %w", b.ID, ap.ID, err)
	}
	s.logger.Info("knowledge batch commit requested", "event", "knowledge_batch_commit_requested",
		"set", r.SetID, "batch", b.ID, "approval", ap.ID, "items", len(r.Decisions), "by", by.String())
	return ap, nil
}

// openBatch opens b; a pending review whose approval was denied, expired,
// withdrawn or unroutable no longer holds the set: it is ended and b opened.
func (s *Service) openBatch(ctx context.Context, b domain.KnowledgeCommitBatch) error {
	err := s.batches.OpenBatch(ctx, b)
	var pe *domain.KnowledgeBatchPendingError
	if !errors.As(err, &pe) || pe.Pending.ID == b.ID || pe.Pending.ApprovalID == "" {
		return err
	}
	ap, gerr := s.hub.Get(ctx, pe.Pending.ApprovalID)
	if gerr != nil || ap.State == domain.ApprovalPending || ap.State == domain.ApprovalApproved {
		return err // still pending, or approved and being applied
	}
	if cerr := s.batches.CloseBatch(ctx, pe.Pending.ID, domain.KnowledgeBatchFailed, "approval "+string(ap.State)); cerr != nil {
		return cerr
	}
	return s.batches.OpenBatch(ctx, b)
}

// notReviewed refuses a candidate an applied review of the set already
// decided, naming who answered that review and when.
func (s *Service) notReviewed(ctx context.Context, ns, set string, cand domain.KnowledgeItemID) error {
	prev, err := s.batches.AppliedBatchFor(ctx, ns, set, cand)
	if err != nil {
		return fmt.Errorf("knowledge batch: earlier reviews of set %q: %w", set, err)
	}
	if prev == nil {
		return nil
	}
	e := &domain.KnowledgeSetReviewedError{Candidate: cand, Batch: *prev}
	if prev.ApprovalID != "" {
		if ap, gerr := s.hub.Get(ctx, prev.ApprovalID); gerr == nil {
			e.ReviewedBy, e.ReviewedAt = domain.ApproverActor(ap.ResolvedBy), ap.ResolvedAt
		}
	}
	return e
}

// reviewable reads a candidate for a review: readable by the requester and the
// person it is for (an unreadable one answers as unknown, as RequestCommit
// does), a proposal, of a designated-actor kind.
func (s *Service) reviewable(ctx context.Context, by, forPerson domain.PrincipalRef, id domain.KnowledgeItemID) (*domain.KnowledgeItem, domain.KindSpec, error) {
	refuse := fmt.Errorf("%w: candidate %q is unknown or not readable by %s", ErrNotProposable, id, by.String())
	if id == "" {
		return nil, domain.KindSpec{}, fmt.Errorf("%w: a decision names no candidate", ErrNotProposable)
	}
	it, err := s.store.GetItem(ctx, id)
	if err != nil {
		s.logger.Info("knowledge batch refused: candidate not read", "event", "knowledge_batch_refused",
			"by", by.String(), "candidate", string(id), "err", err)
		return nil, domain.KindSpec{}, refuse
	}
	for _, reader := range []domain.PrincipalRef{by, forPerson} {
		if !reader.IsZero() && !authz.MayReadKnowledgeItem(ctx, s.authz, reader, it, s.logger) {
			return nil, domain.KindSpec{}, refuse
		}
	}
	spec, err := s.designatedSpec(it.NamespaceID, it.Kind)
	if err != nil {
		return nil, domain.KindSpec{}, err
	}
	if domain.IsKnowledgeCommitRef(it.SourceRef) {
		return nil, domain.KindSpec{}, fmt.Errorf("%w: item %s is already a commit", ErrNotProposable, id)
	}
	return it, spec, nil
}

// Batch returns the knowledge batch id names: the Object of a batch's
// knowledge_commit approval. A plugin reads it to learn which namespace and
// set the approval is about (an area-owner resolver, ADR-0142 D18, ENG-2889).
func (s *Service) Batch(ctx context.Context, id string) (domain.KnowledgeCommitBatch, error) {
	if s.batches == nil {
		return domain.KnowledgeCommitBatch{}, fmt.Errorf("knowledge batch %s: the knowledge store has no batch commit", id)
	}
	b, err := s.batches.GetBatch(ctx, id)
	if err != nil {
		return domain.KnowledgeCommitBatch{}, err
	}
	if b == nil {
		return domain.KnowledgeCommitBatch{}, fmt.Errorf("knowledge batch %s: not found", id)
	}
	return *b, nil
}

// applyBatch is the knowledge_commit handler for a batch approval.
func (s *Service) applyBatch(ctx context.Context, it domain.ApprovalItem) error {
	if s.batches == nil {
		return fmt.Errorf("knowledge batch %s: the knowledge store has no batch commit", it.Object)
	}
	b, err := s.batches.GetBatch(ctx, it.Object)
	if err != nil {
		return fmt.Errorf("knowledge batch commit %s: %w", it.ID, err)
	}
	switch b.State {
	case domain.KnowledgeBatchApplied:
		return nil // a re-run handler: already committed
	case domain.KnowledgeBatchFailed:
		return fmt.Errorf("knowledge batch %s ended as failed (%s); review the set again", b.ID, b.Detail)
	}
	fail := func(err error) error {
		if cerr := s.batches.CloseBatch(ctx, b.ID, domain.KnowledgeBatchFailed, err.Error()); cerr != nil {
			s.logger.Warn("knowledge batch: could not record the failure", "batch", b.ID, "err", cerr)
		}
		s.logger.Info("knowledge batch commit failed; nothing committed", "event", "knowledge_batch_commit_failed",
			"set", b.SetID, "batch", b.ID, "approval", it.ID, "err", err)
		return fmt.Errorf("knowledge batch commit %s: %w", it.ID, err)
	}
	approver := domain.ApproverActor(it.ResolvedBy)
	if !strings.HasPrefix(approver, string(domain.PrincipalUser)+":") {
		// ADR-0166 D3: each committed item is asserted by the reviewer, a
		// person; an agent's (or a standing grant's) answer commits nothing.
		return fail(fmt.Errorf("resolved by %q, which names no person; a knowledge review is a person's answer", it.ResolvedBy))
	}
	at := it.ResolvedAt
	if at.IsZero() {
		at = s.now()
	}
	var items []domain.KnowledgeItem
	kept, fixed, rejected := 0, 0, 0
	for _, d := range b.Decisions {
		if d.Action == domain.KnowledgeCommitReject {
			rejected++
			if len(d.Set) == 0 {
				continue // recorded in the batch, committed nowhere
			}
		}
		cand, err := s.store.GetItem(ctx, d.Candidate)
		if err != nil {
			return fail(fmt.Errorf("candidate %s: %w", d.Candidate, err))
		}
		spec, err := s.designatedSpec(cand.NamespaceID, cand.Kind)
		if err != nil {
			return fail(err)
		}
		committed := domain.KnowledgeItem{
			NamespaceID:    cand.NamespaceID,
			Kind:           cand.Kind,
			EvidenceID:     cand.EvidenceID,
			EntityID:       cand.EntityID,
			AssertedBy:     approver,
			ProposedBy:     cand.AssertedBy,
			AssertedAt:     at.UTC(),
			SourceRef:      domain.KnowledgeCommitSourceRefPrefix + it.ID + ":" + string(cand.ID),
			Negation:       cand.Negation,
			Classification: withFloor(cand.Classification, b.ClassificationFloor),
			ValidFrom:      cand.ValidFrom,
			ValidTo:        cand.ValidTo,
			Values:         cand.Values,
			Citations:      cand.Citations,
		}
		if d.Action == domain.KnowledgeCommitFix {
			// The reviewer's amended candidate, marked as fixed.
			committed.Values = d.Values
			if len(d.Citations) > 0 {
				committed.Citations = d.Citations
				if committed.EvidenceID == "" {
					committed.EvidenceID = d.Citations[0].EvidenceID
				}
			}
			committed.SourceRef += ":fixed"
			fixed++
		} else if d.Action == domain.KnowledgeCommitReject {
			committed.SourceRef += ":rejected"
		} else {
			kept++
		}
		if len(d.Through) > 0 {
			// The state the item passes through first, committed just before
			// the decision in the same transaction (PutItems keeps the order of
			// items of one key); the decision is asserted one microsecond later
			// (Postgres timestamp resolution) so it is the latest assertion.
			through := committed
			through.Values = domain.OverlayValues(committed.Values, d.Through)
			through.SourceRef += ":through"
			if !spec.Designated.Eligible(through) {
				return fail(fmt.Errorf("approver %s is not a designated actor of kind %q and the kind does not admit approved commits",
					approver, cand.Kind))
			}
			items = append(items, through)
			committed.AssertedAt = committed.AssertedAt.Add(time.Microsecond)
		}
		committed.Values = domain.OverlayValues(committed.Values, d.Set)
		if !spec.Designated.Eligible(committed) {
			return fail(fmt.Errorf("approver %s is not a designated actor of kind %q and the kind does not admit approved commits",
				approver, cand.Kind))
		}
		items = append(items, committed)
	}
	if len(items) > 0 {
		if _, err := s.batches.PutItems(ctx, items); err != nil {
			return fail(err)
		}
	}
	detail := fmt.Sprintf("%d kept, %d fixed, %d rejected", kept, fixed, rejected)
	if err := s.batches.CloseBatch(ctx, b.ID, domain.KnowledgeBatchApplied, detail); err != nil {
		// The items are committed (a re-run is a replay); the record lags.
		return fmt.Errorf("knowledge batch %s: committed, but the batch record was not ended: %w", b.ID, err)
	}
	s.logger.Info("knowledge batch committed", "event", "knowledge_batch_committed",
		"set", b.SetID, "batch", b.ID, "approval", it.ID, "approver", approver, "detail", detail)
	return nil
}

// withFloor is tags with every floor tag added (narrow-only), in order.
func withFloor(tags, floor []string) []string {
	out := append([]string(nil), tags...)
	for _, f := range floor {
		found := false
		for _, t := range out {
			if t == f {
				found = true
				break
			}
		}
		if !found {
			out = append(out, f)
		}
	}
	return out
}

// batchID keys a review by its content (AGENTS.md §2.6): the same review sent
// twice is one batch.
func batchID(ns string, by domain.PrincipalRef, r BatchReview) string {
	dec, _ := json.Marshal(r.Decisions)             // plain data: Marshal cannot fail
	floor, _ := json.Marshal(r.ClassificationFloor) // as above
	h := sha256.Sum256([]byte(strings.Join([]string{ns, r.SetID, by.String(), string(dec), string(floor)}, "\x1f")))
	return domain.KnowledgeBatchIDPrefix + hex.EncodeToString(h[:12])
}

// previewBatch is the bounded line an approver sees.
func previewBatch(b domain.KnowledgeCommitBatch, reason string) string {
	n := map[domain.KnowledgeCommitAction]int{}
	for _, d := range b.Decisions {
		n[d.Action]++
	}
	out := fmt.Sprintf("review knowledge set %s: %d keep, %d fix, %d reject — requested by %s",
		b.SetID, n[domain.KnowledgeCommitKeep], n[domain.KnowledgeCommitFix], n[domain.KnowledgeCommitReject], b.RequestedBy)
	if reason != "" {
		out += " — " + reason
	}
	if r := []rune(out); len(r) > 200 {
		out = string(r[:199]) + "…"
	}
	return out
}
