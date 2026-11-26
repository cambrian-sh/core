package app

import (
	"context"
	"errors"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

type twoDimEmbedder struct{ calls int }

func (e *twoDimEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	e.calls++
	return []float32{float32(len(text)), 1}, nil
}

// ADR-0182 gate U10 (seam part): vectors come back in order with the
// configured embedder's identity; a zero principal, an empty or oversized
// call, a vector of the wrong size and a seam without an embedder or an
// identity are refused.
func TestEmbedSeam_ReturnsVectorsWithTheEmbeddersIdentity(t *testing.T) {
	id := domain.EmbedderIdentity{Provider: "ollama", Model: "bge-test:v1", Dimensions: 2}
	emb := &twoDimEmbedder{}
	k, err := newKernelEmbed(emb, id)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	res, err := k.Embed(ctx, domain.UserPrincipal("ana"), []string{"ab", "abcd"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Identity != id || len(res.Vectors) != 2 || res.Vectors[0][0] != 2 || res.Vectors[1][0] != 4 {
		t.Fatalf("result %+v %v", res.Identity, res.Vectors)
	}
	if id.String() != "ollama/bge-test:v1@2" {
		t.Fatalf("identity string %q", id.String())
	}
	if _, err := k.Embed(ctx, domain.PrincipalRef{}, []string{"x"}); !errors.Is(err, domain.ErrQueryDenied) {
		t.Fatalf("zero principal: %v", err)
	}
	for name, texts := range map[string][]string{"none": nil, "blank": {" "}, "too many": make([]string, domain.MaxEmbedTexts+1)} {
		if _, err := k.Embed(ctx, domain.UserPrincipal("ana"), texts); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	wrong, _ := newKernelEmbed(emb, domain.EmbedderIdentity{Provider: "ollama", Model: "m", Dimensions: 3})
	if _, err := wrong.Embed(ctx, domain.UserPrincipal("ana"), []string{"x"}); err == nil {
		t.Fatal("a vector of the wrong size was returned")
	}
	if _, err := newKernelEmbed(nil, id); err == nil {
		t.Fatal("built without an embedder")
	}
	if _, err := newKernelEmbed(emb, domain.EmbedderIdentity{Provider: "ollama"}); err == nil {
		t.Fatal("built without an identity")
	}
	var b kernelBuild
	if b.embedSeamFunc() != nil {
		t.Fatal("an unbuilt seam is offered to plugins")
	}
}
