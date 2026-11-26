package domain

import "time"

// MemorySearchQuery is one search of the principal-serving memory through the
// plugin seam KernelServices.SearchMemory (ADR-0182 D9).
type MemorySearchQuery struct {
	// Text is what to search for; the kernel embeds it with its own embedder.
	Text string
	// TopK caps the hits (0 = DefaultMemorySearchTopK; at most
	// MaxMemorySearchTopK).
	TopK int
	// Before, when set, keeps only rows whose event time (or, without one,
	// ingest time) is before it.
	Before time.Time
}

// Bounds of one memory search.
const (
	DefaultMemorySearchTopK = 20
	MaxMemorySearchTopK     = 100
	// MaxMemorySearchText caps the query text.
	MaxMemorySearchText = 4000
)

// MemoryHit is one row a memory search found, as the principal may read it.
type MemoryHit struct {
	ID           string `json:"id"`
	DocumentType string `json:"document_type,omitempty"`
	// Text is the row's agent-facing surface (its summary when it has one).
	Text  string  `json:"text"`
	Score float64 `json:"score"`
	// SectionPath is the row's structural breadcrumb, when it has one.
	SectionPath string    `json:"section_path,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}
