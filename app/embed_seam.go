package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/cambrian-sh/core/domain"
)

// kernelEmbed is the kernel's implementation of KernelServices.Embed (ADR-0182
// D10): a plugin turns texts into vectors with the kernel's configured
// embedder — the one memory is written with — and learns which embedder that
// was, so every similarity it computes records the embedder's identity. It
// writes nothing: no vector reaches the vector store through this seam.
//
// The embedder and its identity are construction arguments (AGENTS.md §2.3);
// the seam is nil, never a stub, when the kernel has no embedder.
type kernelEmbed struct {
	embedder domain.Embedder
	identity domain.EmbedderIdentity
}

// newKernelEmbed builds the seam; an embedder without a model name has no
// identity to record and is refused.
func newKernelEmbed(embedder domain.Embedder, identity domain.EmbedderIdentity) (*kernelEmbed, error) {
	switch {
	case embedder == nil:
		return nil, errors.New("embed seam: no embedder")
	case strings.TrimSpace(identity.Model) == "" || identity.Dimensions <= 0:
		return nil, errors.New("embed seam: the embedder has no model name or dimensions to record")
	}
	return &kernelEmbed{embedder: embedder, identity: identity}, nil
}

// Embed embeds texts for principal. A zero principal is refused: every call is
// made for someone (ADR-0182 D10).
func (k *kernelEmbed) Embed(ctx context.Context, principal domain.PrincipalRef, texts []string) (domain.EmbedResult, error) {
	if principal.IsZero() {
		return domain.EmbedResult{}, fmt.Errorf("%w: an embed call needs the principal it is made for", domain.ErrQueryDenied)
	}
	if len(texts) == 0 || len(texts) > domain.MaxEmbedTexts {
		return domain.EmbedResult{}, fmt.Errorf("embed seam: 1 to %d texts per call (got %d)", domain.MaxEmbedTexts, len(texts))
	}
	for i, t := range texts {
		if strings.TrimSpace(t) == "" || utf8.RuneCountInString(t) > domain.MaxEmbedTextRunes {
			return domain.EmbedResult{}, fmt.Errorf("embed seam: text %d is empty or longer than %d characters", i, domain.MaxEmbedTextRunes)
		}
	}
	vecs, err := domain.EmbedBatchForwarder(k.embedder, ctx, texts)
	if err != nil {
		return domain.EmbedResult{}, fmt.Errorf("embed seam: %w", err)
	}
	if len(vecs) != len(texts) {
		return domain.EmbedResult{}, fmt.Errorf("embed seam: %d vectors for %d texts", len(vecs), len(texts))
	}
	for i, v := range vecs {
		if len(v) != k.identity.Dimensions {
			return domain.EmbedResult{}, fmt.Errorf("embed seam: vector %d has %d dimensions, the embedder declares %d", i, len(v), k.identity.Dimensions)
		}
	}
	return domain.EmbedResult{Identity: k.identity, Vectors: vecs}, nil
}

// embedSeamFunc is KernelServices.Embed: nil when the seam was not built.
func (b *kernelBuild) embedSeamFunc() func(context.Context, domain.PrincipalRef, []string) (domain.EmbedResult, error) {
	if b.embedSeam == nil {
		return nil
	}
	return b.embedSeam.Embed
}
