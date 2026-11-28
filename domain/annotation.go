package domain

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Annotations of kinds and properties (ADR-0187 D1, D3, D4; owner decision D3,
// 2026-11-28; ENG-3106). A kind or a property may say in plain words what it
// means, with business synonyms, so an agent can match a question to the data
// by meaning. The text is DATA: it changes no validation, no resolution and no
// object table, and a change to it is classified additive and applied live
// (ClassifyOntologyChange). Who drafted it (Source) and the person who
// approved it (ApprovedBy, ApprovedAt) travel with it; an annotation without
// an approver is a draft and is never shown to agents (D2, read side).
//
// Rollback (D4): stored declaration rows are read leniently, so an older
// binary loads them and ignores the field; but a change it then applies to an
// annotated kind replaces the whole kind (OntologyDoc.Overlay replaces by
// name) and drops its annotation. TestOntologyDoc_OverlayDropsAnUnrestatedAnnotation
// pins that behaviour; the release note says not to change annotated kinds
// after a rollback until the upgrade.

// Annotation is a kind's or a property's plain-words meaning.
type Annotation struct {
	Description string     `json:"description,omitempty"`
	Synonyms    []string   `json:"synonyms,omitempty"`
	Source      string     `json:"source,omitempty"`
	ApprovedBy  string     `json:"approved_by,omitempty"`
	ApprovedAt  *time.Time `json:"approved_at,omitempty"`
	// Scan is the kernel's content-scan verdict on the text, stamped when it
	// is written (annotation_safety.go, ADR-0187 D6); a writer's value is
	// replaced. Not compared by the classifier.
	Scan *AnnotationScan `json:"scan,omitempty"`
}

// Approved reports whether a person approved the annotation (D2).
func (a *Annotation) Approved() bool {
	return a != nil && strings.TrimSpace(a.ApprovedBy) != ""
}

func annotationEqual(a, b *Annotation) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	}
	at := func(t *time.Time) time.Time {
		if t == nil {
			return time.Time{}
		}
		return t.UTC()
	}
	return a.Description == b.Description && slices.Equal(a.Synonyms, b.Synonyms) && a.Source == b.Source &&
		a.ApprovedBy == b.ApprovedBy && at(a.ApprovedAt).Equal(at(b.ApprovedAt))
}

// AnnotationLimits bound an annotation's text (configuration,
// execution.ontology; zero fields take the defaults).
type AnnotationLimits struct {
	MaxDescription   int
	MaxSynonyms      int
	MaxSynonymLength int
}

// Default annotation limits: a short paragraph, a handful of business terms.
const (
	DefaultAnnotationMaxDescription   = 1000
	DefaultAnnotationMaxSynonyms      = 20
	DefaultAnnotationMaxSynonymLength = 80
)

// WithDefaults is l with every zero field at its default.
func (l AnnotationLimits) WithDefaults() AnnotationLimits {
	if l.MaxDescription <= 0 {
		l.MaxDescription = DefaultAnnotationMaxDescription
	}
	if l.MaxSynonyms <= 0 {
		l.MaxSynonyms = DefaultAnnotationMaxSynonyms
	}
	if l.MaxSynonymLength <= 0 {
		l.MaxSynonymLength = DefaultAnnotationMaxSynonymLength
	}
	return l
}

// ErrAnnotationRefused marks an annotation outside its limits.
var ErrAnnotationRefused = errors.New("annotation refused")

// Validate checks an annotation against l: plain text within the length and
// count limits, no control characters, no empty or duplicate synonym.
func (a *Annotation) Validate(subject string, l AnnotationLimits) error {
	if a == nil {
		return nil
	}
	l = l.WithDefaults()
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s: %s", ErrAnnotationRefused, subject, fmt.Sprintf(format, args...))
	}
	if n := utf8.RuneCountInString(a.Description); n > l.MaxDescription {
		return refuse("description of %d characters exceeds %d", n, l.MaxDescription)
	}
	if hasControl(a.Description, true) {
		return refuse("description holds control characters; plain text only")
	}
	if len(a.Synonyms) > l.MaxSynonyms {
		return refuse("%d synonyms exceed %d", len(a.Synonyms), l.MaxSynonyms)
	}
	seen := map[string]bool{}
	for _, s := range a.Synonyms {
		t := strings.TrimSpace(s)
		switch {
		case t == "":
			return refuse("an empty synonym")
		case utf8.RuneCountInString(t) > l.MaxSynonymLength:
			return refuse("synonym %q exceeds %d characters", t, l.MaxSynonymLength)
		case hasControl(t, false):
			return refuse("synonym %q holds control characters", t)
		case seen[strings.ToLower(t)]:
			return refuse("synonym %q is listed twice", t)
		}
		seen[strings.ToLower(t)] = true
	}
	for name, v := range map[string]string{"source": a.Source, "approved_by": a.ApprovedBy} {
		if hasControl(v, false) || utf8.RuneCountInString(v) > l.MaxSynonymLength*4 {
			return refuse("%s is not a short plain reference", name)
		}
	}
	if a.ApprovedAt != nil && strings.TrimSpace(a.ApprovedBy) == "" {
		return refuse("approved_at without approved_by")
	}
	return nil
}

func hasControl(s string, allowNewline bool) bool {
	for _, r := range s {
		if unicode.IsControl(r) && !(allowNewline && (r == '\n' || r == '\t')) {
			return true
		}
	}
	return false
}

// ValidateAnnotations checks every annotation of doc against l.
func ValidateAnnotations(doc OntologyDoc, l AnnotationLimits) error {
	for _, r := range doc.Relations {
		if err := r.Annotation.Validate("relation "+r.Name, l); err != nil {
			return err
		}
	}
	for _, k := range doc.Kinds {
		if err := k.Annotation.Validate("kind "+k.Kind, l); err != nil {
			return err
		}
		for p, v := range k.Predicates {
			if err := v.Annotation.Validate("kind "+k.Kind+"."+p, l); err != nil {
				return err
			}
		}
	}
	return nil
}

// Unannotated is k without its own and its properties' annotations: what an
// object table's fingerprint is computed from, so an annotation change
// rebuilds no table (D3: applied live).
func (k KindSpec) Unannotated() KindSpec {
	k.Annotation = nil
	if len(k.Predicates) > 0 {
		ps := make(map[string]ValueSpec, len(k.Predicates))
		for n, v := range k.Predicates {
			v.Annotation = nil
			ps[n] = v
		}
		k.Predicates = ps
	}
	return k
}
