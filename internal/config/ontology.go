package config

import "github.com/cambrian-sh/core/domain"

// OntologyConfig is execution.ontology: settings of the live declarations
// (ADR-0149). A new block rather than fields on ExecutionConfig (AGENTS.md
// §3.4). Read at the composition root by app.bootMemory, which passes the
// annotation limits to ontology.Load (WithAnnotationLimits). Zero values take
// the documented defaults, so an existing file needs no new keys (additive
// block: no schema-version change).
type OntologyConfig struct {
	// AnnotationMaxDescription bounds a kind's or property's annotation
	// description in characters (ADR-0187 D1). 0 => 1000.
	AnnotationMaxDescription int `json:"annotation_max_description,omitempty"`
	// AnnotationMaxSynonyms bounds how many synonyms an annotation lists.
	// 0 => 20.
	AnnotationMaxSynonyms int `json:"annotation_max_synonyms,omitempty"`
	// AnnotationMaxSynonymLength bounds one synonym in characters. 0 => 80.
	AnnotationMaxSynonymLength int `json:"annotation_max_synonym_length,omitempty"`
}

// AnnotationLimits is the block's annotation limits, defaults applied.
func (c OntologyConfig) AnnotationLimits() domain.AnnotationLimits {
	return domain.AnnotationLimits{MaxDescription: c.AnnotationMaxDescription, MaxSynonyms: c.AnnotationMaxSynonyms,
		MaxSynonymLength: c.AnnotationMaxSynonymLength}.WithDefaults()
}
