package domain

import "fmt"

// EmbedderIdentity names the embedder that produced a vector (ADR-0182 D10):
// every similarity score computed from its vectors records it, so scores of
// two embedders are never mixed in one comparison.
type EmbedderIdentity struct {
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	Dimensions int    `json:"dimensions"`
}

// String is the identity as one token ("ollama/bge-large:v1.5@1024").
func (e EmbedderIdentity) String() string {
	return fmt.Sprintf("%s/%s@%d", e.Provider, e.Model, e.Dimensions)
}

// EmbedResult is one call of the plugin embed seam KernelServices.Embed:
// one vector per text, in order, and the embedder that made them.
type EmbedResult struct {
	Identity EmbedderIdentity `json:"identity"`
	Vectors  [][]float32      `json:"-"`
}

// Bounds of one embed call.
const (
	MaxEmbedTexts     = 64
	MaxEmbedTextRunes = 8000
)
