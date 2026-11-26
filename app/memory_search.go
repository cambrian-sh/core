package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/cambrian-sh/core/domain"
)

// kernelMemorySearch is the kernel's implementation of KernelServices.SearchMemory
// (ADR-0182 D9): a plugin searches principal-serving memory AS a principal, and
// the KERNEL decides what that principal may see. It is the search-shaped sibling
// of kernelDocumentReader and follows it exactly:
//
//   - It runs the memory stack's own recall pass read as the principal,
//     QueryService.MatchesFor (SearchMatches with RecallFor's read-as) —
//     query-prefixed embedding, dense and lexical fusion, the Stage-A blend, the
//     relevance floor — over MemoryStack.Reader(), the tier-1 enforcing store
//     (AGENTS.md §2.1). It re-implements no retrieval (§4.3), and SearchMatches is
//     the read-only pass: no associative spreading, no Hebbian reinforcement, no
//     agentic wrap, so a plugin's search changes nothing it reads. The pass
//     resolves the principal's predicate itself, from the same kernel
//     Authorizer, and shadows any scope left on the context.
//   - It takes a principal, never a predicate. A seam accepting a *TagPredicate
//     would let the plugin choose its own scope (the QueryKnowledge reasoning,
//     ADR-0118 D1).
//   - The read predicate is also resolved HERE, from the kernel's effective
//     Authorizer held from construction (AGENTS.md §2.3), so a principal with no
//     read is refused with ErrQueryDenied before anything is read; inside the
//     pass the predicate goes both ways, into the store's query and on the
//     context for by-id reads (§2.4). The seam never seeds a bypass itself: a bypass reaches it
//     only as the Authorizer's own answer (the OSS AllowAllAuthorizer), exactly as
//     for QueryKnowledge.
type kernelMemorySearch struct {
	recall     matchSearcher
	authorizer domain.Authorizer
}

// matchSearcher is the slice of memory.QueryService the seam runs.
type matchSearcher interface {
	MatchesFor(ctx context.Context, p domain.PrincipalRef, query string) ([]domain.SearchResult, error)
}

// newKernelMemorySearch builds the seam over the memory stack's recall pass and
// the kernel's resolved Authorizer. Both are required: a search without its
// decision point would have no scope to apply, and one attached later by a setter
// would be one missed call from reading unscoped (AGENTS.md §2.3).
func newKernelMemorySearch(recall matchSearcher, authorizer domain.Authorizer) (*kernelMemorySearch, error) {
	switch {
	case recall == nil:
		return nil, errors.New("memory search: no recall pass (the memory stack's query service)")
	case authorizer == nil:
		return nil, errors.New("memory search: no authorizer: the seam resolves every principal's scope itself")
	}
	return &kernelMemorySearch{recall: recall, authorizer: authorizer}, nil
}

// Search runs one search as principal. A zero principal, or one the Authorizer
// grants no read predicate, is refused with domain.ErrQueryDenied — the same
// refusal QueryKnowledge gives, so one seam cannot be used to learn what another
// withholds.
func (s *kernelMemorySearch) Search(ctx context.Context, principal domain.PrincipalRef, q domain.MemorySearchQuery) ([]domain.MemoryHit, error) {
	if principal.IsZero() {
		return nil, fmt.Errorf("%w: memory search needs the principal it reads as", domain.ErrQueryDenied)
	}
	text := strings.TrimSpace(q.Text)
	switch {
	case text == "":
		return nil, errors.New("memory search: empty query text")
	case utf8.RuneCountInString(text) > domain.MaxMemorySearchText:
		return nil, fmt.Errorf("memory search: query text longer than %d characters", domain.MaxMemorySearchText)
	case q.TopK < 0 || q.TopK > domain.MaxMemorySearchTopK:
		return nil, fmt.Errorf("memory search: top_k %d is outside 0..%d", q.TopK, domain.MaxMemorySearchTopK)
	}
	if _, err := s.scope(ctx, principal); err != nil {
		return nil, err
	}
	scoped := domain.WithPrincipal(ctx, principal)
	if !q.Before.IsZero() {
		scoped = domain.WithEventTimeQuery(scoped, domain.EventTimeQuery{EventBefore: q.Before})
	}
	res, err := s.recall.MatchesFor(scoped, principal, text)
	if err != nil {
		return nil, fmt.Errorf("memory search: %w", err)
	}
	topK := q.TopK
	if topK == 0 {
		topK = domain.DefaultMemorySearchTopK
	}
	out := make([]domain.MemoryHit, 0, min(len(res), topK))
	for _, r := range res {
		if len(out) == topK {
			break
		}
		d := r.Document
		surface := d.Summary
		if surface == "" {
			surface = d.Text
		}
		out = append(out, domain.MemoryHit{ID: d.ID, DocumentType: d.DocumentType, Text: surface, Score: r.Score,
			SectionPath: d.SectionPath, CreatedAt: d.CreatedAt})
	}
	return out, nil
}

// scope resolves the principal's read predicate from the Authorizer, for every
// principal the system one included: the seam itself never answers with a
// kernel-internal scope (ScopeSystem is the bypass, for reads on behalf of no
// principal, and a plugin always reads on behalf of one).
func (s *kernelMemorySearch) scope(ctx context.Context, p domain.PrincipalRef) (*domain.TagPredicate, error) {
	pred, dec := s.authorizer.ReadFilter(ctx, p, domain.SurfaceFromContext(ctx))
	if pred == nil {
		slog.DebugContext(ctx, "memory search denied: no read predicate",
			slog.String("principal", p.String()), slog.String("reason", string(dec.Reason)))
		return nil, fmt.Errorf("%w: %s", domain.ErrQueryDenied, dec.Reason)
	}
	return pred, nil
}

// memorySearchSeam is KernelServices.SearchMemory: nil when the seam was not
// built (no embedder), so a plugin sees an absent seam, never one that fails.
func (b *kernelBuild) memorySearchSeam() func(context.Context, domain.PrincipalRef, domain.MemorySearchQuery) ([]domain.MemoryHit, error) {
	if b.memSearch == nil {
		return nil
	}
	return b.memSearch.Search
}
