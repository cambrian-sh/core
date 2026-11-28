package domain

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Prompt-injection safeguards of annotations (ADR-0187 D2, D5, D6; ENG-3132).
// An annotation is free text an agent reads, so:
//
//   - the kernel scans every annotation it writes (the content scanner,
//     ADR-0139 D13): a dangerous verdict refuses the change; a suspicious one
//     is written and reported to the person applying or approving it
//     (OntologyApplyResult.Notes, the draft's approval line), and it is never
//     shown to an agent;
//   - the approval fields are the kernel's, never the writer's: a new or
//     edited annotation records the person who applied or approved the
//     change as ApprovedBy, with the time; a restated, unchanged annotation
//     keeps its approval; an agent never approves (an agent-authored write
//     leaves ApprovedBy empty);
//   - an agent reads an annotation only through ForAgent / ForAgents: a
//     person approved it and its text scanned clean;
//   - a synonym that equals another kind's or property's name or synonym in
//     the namespace is reported when the change is applied or drafted, not
//     refused (two words may rightly overlap; the person decides).
//
// decision (ENG-3132): a suspicious annotation is written, not held in a
// queue of its own, because every write that reaches the store is already a
// person's act (an operator's apply after a dry run, a package install a
// person approved, an approved draft) and the verdict is shown to that
// person; the agent read side hides it until someone rewrites it clean.

// Content-scan verdicts of an annotation (the content scanner's words).
const (
	AnnotationScanClean      = "clean"
	AnnotationScanSuspicious = "suspicious"
	AnnotationScanDangerous  = "dangerous"
)

// AnnotationScan is the kernel's content-scan verdict on an annotation's
// text, stamped when the annotation is written. A writer's value is replaced.
type AnnotationScan struct {
	Verdict  string   `json:"verdict"`
	Findings []string `json:"findings,omitempty"`
}

// AnnotationScanner scans text and returns its verdict and findings.
type AnnotationScanner func(text string) (verdict string, findings []string)

// AnnotationNote is one annotation the person applying a change should see:
// a scan verdict that is not clean, or a synonym collision.
type AnnotationNote struct {
	Subject  string
	Verdict  string
	Findings []string
}

func (n AnnotationNote) String() string {
	if len(n.Findings) == 0 {
		return n.Subject + ": " + n.Verdict
	}
	return n.Subject + ": " + n.Verdict + " (" + strings.Join(n.Findings, "; ") + ")"
}

// scanText is what a scan reads of an annotation: the description and every
// synonym.
func (a *Annotation) scanText() string {
	return strings.Join(append([]string{a.Description}, a.Synonyms...), "\n")
}

func sameText(a, b *Annotation) bool {
	if a == nil || b == nil {
		return false
	}
	if a.Description != b.Description || len(a.Synonyms) != len(b.Synonyms) {
		return false
	}
	for i := range a.Synonyms {
		if a.Synonyms[i] != b.Synonyms[i] {
			return false
		}
	}
	return true
}

// IsAgentAuthor reports whether an author or approver string names an agent:
// an agent drafts annotations, it never approves them.
func IsAgentAuthor(author string) bool {
	return strings.HasPrefix(strings.TrimSpace(author), string(PrincipalAgent)+":")
}

// StampAnnotations returns change with the kernel's fields on every
// annotation it carries (D2, D6): the scan verdict, and the approval. An
// annotation whose text equals the current one of the same subject keeps the
// current approval; a new or edited one is approved by author at `at`
// (an agent author approves nothing), with Source defaulting to author.
// The notes list every verdict that is not clean.
func StampAnnotations(cur, change OntologyDoc, author string, at time.Time, scan AnnotationScanner) (OntologyDoc, []AnnotationNote) {
	curKinds := map[string]KindSpec{}
	for _, k := range cur.Kinds {
		curKinds[k.Kind] = k
	}
	var notes []AnnotationNote
	stamp := func(subject string, nw, old *Annotation) *Annotation {
		if nw == nil {
			return nil
		}
		a := *nw
		a.Synonyms = append([]string(nil), nw.Synonyms...)
		if sameText(&a, old) {
			a.Source, a.ApprovedBy, a.ApprovedAt = old.Source, old.ApprovedBy, old.ApprovedAt
		} else {
			if strings.TrimSpace(a.Source) == "" {
				a.Source = author
			}
			a.ApprovedBy, a.ApprovedAt = "", nil
			if !IsAgentAuthor(author) && strings.TrimSpace(author) != "" {
				t := at.UTC()
				a.ApprovedBy, a.ApprovedAt = author, &t
			}
		}
		a.Scan = nil
		if scan != nil {
			v, f := scan(a.scanText())
			a.Scan = &AnnotationScan{Verdict: v, Findings: f}
			if v != AnnotationScanClean {
				notes = append(notes, AnnotationNote{Subject: subject, Verdict: v, Findings: f})
			}
		}
		return &a
	}
	out := change
	curRels := map[string]RelationSpec{}
	for _, r := range cur.Relations {
		curRels[r.Name] = r
	}
	if len(change.Relations) > 0 {
		out.Relations = make([]RelationSpec, len(change.Relations))
		for i, r := range change.Relations {
			r.Annotation = stamp("relation "+r.Name, r.Annotation, curRels[r.Name].Annotation)
			out.Relations[i] = r
		}
	}
	out.Kinds = make([]KindSpec, len(change.Kinds))
	for i, k := range change.Kinds {
		old := curKinds[k.Kind]
		k.Annotation = stamp("kind "+k.Kind, k.Annotation, old.Annotation)
		if len(k.Predicates) > 0 {
			ps := make(map[string]ValueSpec, len(k.Predicates))
			names := make([]string, 0, len(k.Predicates))
			for n := range k.Predicates {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				v := k.Predicates[n]
				v.Annotation = stamp("kind "+k.Kind+"."+n, v.Annotation, old.Predicates[n].Annotation)
				ps[n] = v
			}
			k.Predicates = ps
		}
		out.Kinds[i] = k
	}
	return out, notes
}

// DangerousAnnotations are the notes whose verdict refuses the change.
func DangerousAnnotations(notes []AnnotationNote) []AnnotationNote {
	var out []AnnotationNote
	for _, n := range notes {
		if n.Verdict == AnnotationScanDangerous {
			out = append(out, n)
		}
	}
	return out
}

// ForAgent is the annotation as an agent may read it (D2, D5): nil unless a
// person approved it and its text scanned clean. The returned copy keeps the
// provenance (Source, ApprovedBy, ApprovedAt) and drops the scan record.
func (a *Annotation) ForAgent() *Annotation {
	if !a.Approved() || a.Scan == nil || a.Scan.Verdict != AnnotationScanClean || IsAgentAuthor(a.ApprovedBy) {
		return nil
	}
	c := *a
	c.Synonyms = append([]string(nil), a.Synonyms...)
	c.Scan = nil
	return &c
}

// ForAgents is k as an agent may read it: every annotation that ForAgent
// would hide is removed.
func (k KindSpec) ForAgents() KindSpec {
	k.Annotation = k.Annotation.ForAgent()
	if len(k.Predicates) > 0 {
		ps := make(map[string]ValueSpec, len(k.Predicates))
		for n, v := range k.Predicates {
			v.Annotation = v.Annotation.ForAgent()
			ps[n] = v
		}
		k.Predicates = ps
	}
	return k
}

// ForAgents is r as an agent may read it: an annotation ForAgent would hide
// is removed (ENG-3127).
func (r RelationSpec) ForAgents() RelationSpec {
	r.Annotation = r.Annotation.ForAgent()
	return r
}

// SynonymCollisions reports every synonym the change's annotations declare
// that equals (case-insensitive) another kind's name, another property's
// name, or another subject's synonym in next (D6.5), sorted.
func SynonymCollisions(next, change OntologyDoc) []string {
	type owner struct{ subject, what string }
	names := map[string][]owner{}
	addName := func(word, subject, what string) {
		w := strings.ToLower(strings.TrimSpace(word))
		if w != "" {
			names[w] = append(names[w], owner{subject, what})
		}
	}
	for _, r := range next.Relations {
		rs := "relation " + r.Name
		addName(r.Name, rs, "the name of")
		if r.Annotation != nil {
			for _, s := range r.Annotation.Synonyms {
				addName(s, rs, "a synonym of")
			}
		}
	}
	for _, k := range next.Kinds {
		ks := "kind " + k.Kind
		addName(k.Kind, ks, "the name of")
		if k.Annotation != nil {
			for _, s := range k.Annotation.Synonyms {
				addName(s, ks, "a synonym of")
			}
		}
		for p, v := range k.Predicates {
			ps := ks + "." + p
			addName(p, ps, "the name of")
			if v.Annotation != nil {
				for _, s := range v.Annotation.Synonyms {
					addName(s, ps, "a synonym of")
				}
			}
		}
	}
	seen := map[string]bool{}
	var out []string
	check := func(subject string, a *Annotation) {
		if a == nil {
			return
		}
		for _, s := range a.Synonyms {
			for _, o := range names[strings.ToLower(strings.TrimSpace(s))] {
				if o.subject == subject {
					continue
				}
				line := fmt.Sprintf("synonym %q of %s is also %s %s", s, subject, o.what, o.subject)
				if !seen[line] {
					seen[line] = true
					out = append(out, line)
				}
			}
		}
	}
	for _, r := range change.Relations {
		check("relation "+r.Name, r.Annotation)
	}
	for _, k := range change.Kinds {
		check("kind "+k.Kind, k.Annotation)
		for p, v := range k.Predicates {
			check("kind "+k.Kind+"."+p, v.Annotation)
		}
	}
	sort.Strings(out)
	return out
}
