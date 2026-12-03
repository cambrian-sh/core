package domain

import (
	"sort"
	"strings"
	"unicode"
)

// Answerability: does the declared ontology cover what a question names?
// (ENG-3461, owner decision 2026-12-03: a core read tool now, the premium
// catalogue reusing this matcher later.)
//
// An agent pulls the entities (things: orders, suppliers) and the measures
// (quantities, attributes: delay, unit price) out of a question and asks,
// before it answers from data, whether the organisation declared them. The
// matcher grades each item against the declared kinds, their properties and
// the relations, and against the APPROVED annotations only (ADR-0187: the
// matcher reads the document through ForAgents itself, so a draft or a
// suspicious annotation never makes an item covered, whatever the caller
// passes).
//
// It is deterministic and has no thresholds (a numeric cut-off would be a
// policy value, AGENTS.md §3.4). The grade is structural:
//
//   - covered: the item equals a declared name or an approved synonym, after
//     normalisation (case, separators, camelCase, a trailing plural s);
//   - partly covered: the item shares a word with a declared name or an
//     approved synonym, or every word of it appears in an approved
//     description;
//   - not declared: neither; the closest names are those spelt most alike
//     (letter-trigram overlap), offered so the agent can tell the person what
//     the data does have.
//
// It is advisory: it reads declarations, never data, and blocks nothing. A
// covered item may still have no values the caller may read.

// Answerability grades.
const (
	AnswerabilityCovered     = "covered"
	AnswerabilityPartly      = "partly_covered"
	AnswerabilityNotDeclared = "not_declared"
)

// Roles an item plays in the question.
const (
	AnswerabilityEntity  = "entity"
	AnswerabilityMeasure = "measure"
)

// How a declared name matched an item.
const (
	AnswerabilityViaName     = "name"
	AnswerabilityViaSynonym  = "synonym"
	AnswerabilityViaWords    = "shared_words"
	AnswerabilityViaMeaning  = "meaning"
	AnswerabilityViaSpelling = "spelling"
)

// What a declared name names.
const (
	AnswerabilityKind     = "kind"
	AnswerabilityProperty = "property"
	AnswerabilityRelation = "relation"
)

// AnswerabilityDefaultClosest bounds the names listed per item when the
// caller passes no bound.
const AnswerabilityDefaultClosest = 3

// AnswerabilityTerm is one item the agent pulled out of a question.
type AnswerabilityTerm struct {
	Text string
	// Role is AnswerabilityEntity or AnswerabilityMeasure; it orders the
	// matches (an entity prefers a kind or a relation, a measure a
	// property), it never changes a grade. "" = no preference.
	Role string
}

// AnswerabilityMatch is one declared name an item matched or came close to.
type AnswerabilityMatch struct {
	// Name is the declared name: the kind, "kind.property", or the relation.
	Name string `json:"name"`
	// What is AnswerabilityKind, AnswerabilityProperty or AnswerabilityRelation.
	What string `json:"what"`
	// Kind is the kind a property belongs to.
	Kind string `json:"kind,omitempty"`
	// Via is how it matched (AnswerabilityVia*).
	Via string `json:"via"`
	// Matched is the synonym or the shared words that matched, when not the
	// name itself.
	Matched string `json:"matched,omitempty"`
	// Meaning is the approved description, when there is one.
	Meaning string `json:"meaning,omitempty"`

	score float64
	role  string
}

// AnswerabilityGrade is one item's grade with the closest declared names.
type AnswerabilityGrade struct {
	Term    string               `json:"term"`
	Role    string               `json:"role,omitempty"`
	Grade   string               `json:"coverage"`
	Closest []AnswerabilityMatch `json:"closest"`
}

// answerSubject is one declared name with the words an item can match.
type answerSubject struct {
	name, what, kind string
	labels           []answerLabel // the name first, then the approved synonyms
	meaning          string
	meaningWords     map[string]bool
}

type answerLabel struct {
	text, key string
	words     []string
	synonym   bool
}

// GradeAnswerability grades every term against doc's declarations as an agent
// may read them (ForAgents). maxClosest bounds the names listed per item
// (<= 0 ⇒ AnswerabilityDefaultClosest). The result is in the order of terms;
// a blank term is skipped.
func GradeAnswerability(doc OntologyDoc, terms []AnswerabilityTerm, maxClosest int) []AnswerabilityGrade {
	if maxClosest <= 0 {
		maxClosest = AnswerabilityDefaultClosest
	}
	subjects := answerSubjects(doc)
	out := make([]AnswerabilityGrade, 0, len(terms))
	for _, t := range terms {
		text := strings.TrimSpace(t.Text)
		if text == "" {
			continue
		}
		out = append(out, gradeOne(subjects, text, t.Role, maxClosest))
	}
	return out
}

func answerSubjects(doc OntologyDoc) []answerSubject {
	var out []answerSubject
	add := func(name, what, kind string, a *Annotation) {
		s := answerSubject{name: name, what: what, kind: kind}
		label := name
		if what == AnswerabilityProperty {
			label = strings.TrimPrefix(name, kind+".")
		}
		s.labels = append(s.labels, newAnswerLabel(label, false))
		if a != nil {
			for _, syn := range a.Synonyms {
				if strings.TrimSpace(syn) != "" {
					s.labels = append(s.labels, newAnswerLabel(syn, true))
				}
			}
			if d := strings.TrimSpace(a.Description); d != "" {
				s.meaning = d
				s.meaningWords = map[string]bool{}
				for _, w := range answerWords(d) {
					s.meaningWords[w] = true
				}
			}
		}
		out = append(out, s)
	}
	for _, k := range doc.Kinds {
		k = k.ForAgents()
		add(k.Kind, AnswerabilityKind, "", k.Annotation)
		props := make([]string, 0, len(k.Predicates))
		for p := range k.Predicates {
			props = append(props, p)
		}
		sort.Strings(props)
		for _, p := range props {
			add(k.Kind+"."+p, AnswerabilityProperty, k.Kind, k.Predicates[p].Annotation)
		}
	}
	for _, r := range doc.Relations {
		r = r.ForAgents()
		add(r.Name, AnswerabilityRelation, "", r.Annotation)
		if inv := strings.TrimSpace(r.Inverse); inv != "" && inv != r.Name {
			// The inverse is the same verb read from the other end: one more
			// declared name of the relation.
			last := &out[len(out)-1]
			last.labels = append(last.labels, newAnswerLabel(inv, false))
		}
	}
	return out
}

func newAnswerLabel(text string, synonym bool) answerLabel {
	w := answerWords(text)
	return answerLabel{text: strings.TrimSpace(text), key: strings.Join(w, " "), words: w, synonym: synonym}
}

func gradeOne(subjects []answerSubject, text, role string, maxClosest int) AnswerabilityGrade {
	g := AnswerabilityGrade{Term: text, Role: role, Grade: AnswerabilityNotDeclared}
	words := answerWords(text)
	key := strings.Join(words, " ")
	content := contentWords(words)

	var exact, partial []AnswerabilityMatch
	for _, s := range subjects {
		if m, ok := s.exact(key); ok {
			exact = append(exact, m)
			continue
		}
		if m, ok := s.partial(content); ok {
			partial = append(partial, m)
		}
	}
	var pick []AnswerabilityMatch
	switch {
	case len(exact) > 0:
		g.Grade, pick = AnswerabilityCovered, exact
	case len(partial) > 0:
		g.Grade, pick = AnswerabilityPartly, partial
	default:
		pick = spellingMatches(subjects, key)
	}
	sortAnswerMatches(pick, role)
	if len(pick) > maxClosest {
		pick = pick[:maxClosest]
	}
	if pick == nil {
		pick = []AnswerabilityMatch{}
	}
	g.Closest = pick
	return g
}

func (s answerSubject) match(via, matched string, score float64) AnswerabilityMatch {
	return AnswerabilityMatch{Name: s.name, What: s.what, Kind: s.kind, Via: via, Matched: matched,
		Meaning: s.meaning, score: score, role: answerRoleOf(s.what)}
}

func (s answerSubject) exact(key string) (AnswerabilityMatch, bool) {
	if key == "" {
		return AnswerabilityMatch{}, false
	}
	for i, l := range s.labels {
		if l.key != key {
			continue
		}
		if l.synonym {
			return s.match(AnswerabilityViaSynonym, l.text, 1), true
		}
		if i > 0 { // a relation's inverse name
			return s.match(AnswerabilityViaName, l.text, 1), true
		}
		return s.match(AnswerabilityViaName, "", 1), true
	}
	return AnswerabilityMatch{}, false
}

// partial: the share of words in common with the best label (shared words
// over all words of both), or, failing that, every content word of the item
// in the approved description.
func (s answerSubject) partial(content []string) (AnswerabilityMatch, bool) {
	if len(content) == 0 {
		return AnswerabilityMatch{}, false
	}
	best, bestShared, bestLabel := 0.0, []string(nil), answerLabel{}
	for _, l := range s.labels {
		lw := contentWords(l.words)
		shared := sharedWords(content, lw)
		if len(shared) == 0 {
			continue
		}
		score := float64(len(shared)) / float64(len(unionWords(content, lw)))
		if score > best {
			best, bestShared, bestLabel = score, shared, l
		}
	}
	if best > 0 {
		m := s.match(AnswerabilityViaWords, strings.Join(bestShared, " "), best)
		if bestLabel.synonym {
			m.Matched = bestLabel.text + ": " + m.Matched
		}
		return m, true
	}
	if len(s.meaningWords) > 0 {
		for _, w := range content {
			if !s.meaningWords[w] {
				return AnswerabilityMatch{}, false
			}
		}
		// Below any shared-name match of the same item: a description is
		// looser evidence than a name.
		return s.match(AnswerabilityViaMeaning, strings.Join(content, " "), 0), true
	}
	return AnswerabilityMatch{}, false
}

func spellingMatches(subjects []answerSubject, key string) []AnswerabilityMatch {
	grams := trigrams(key)
	if len(grams) == 0 {
		return nil
	}
	var out []AnswerabilityMatch
	for _, s := range subjects {
		best, bestLabel := 0.0, answerLabel{}
		for _, l := range s.labels {
			if d := dice(grams, trigrams(l.key)); d > best {
				best, bestLabel = d, l
			}
		}
		if best > 0 {
			m := s.match(AnswerabilityViaSpelling, "", best)
			if bestLabel.synonym {
				m.Matched = bestLabel.text
			}
			out = append(out, m)
		}
	}
	return out
}

func answerRoleOf(what string) string {
	if what == AnswerabilityProperty {
		return AnswerabilityMeasure
	}
	return AnswerabilityEntity
}

// sortAnswerMatches orders by score, then the role the item plays (an entity
// prefers kinds and relations, a measure properties), then by name.
func sortAnswerMatches(ms []AnswerabilityMatch, role string) {
	sort.SliceStable(ms, func(i, j int) bool {
		a, b := ms[i], ms[j]
		if a.score != b.score {
			return a.score > b.score
		}
		if role != "" && (a.role == role) != (b.role == role) {
			return a.role == role
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Via < b.Via
	})
}

// answerWords splits text into normalised words: camelCase and every
// non-letter, non-digit rune separate words; words are lower-cased and a
// trailing plural s is dropped ("Orders" and "order" are one word). Both
// sides of every comparison are normalised alike, so the plural rule only
// has to be consistent, not grammatical.
func answerWords(text string) []string {
	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, singular(strings.ToLower(string(cur))))
			cur = cur[:0]
		}
	}
	var prev rune
	for _, r := range text {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if unicode.IsUpper(r) && len(cur) > 0 && unicode.IsLower(prev) {
				flush()
			}
			cur = append(cur, r)
		default:
			flush()
		}
		prev = r
	}
	flush()
	return words
}

func singular(w string) string {
	switch {
	case len(w) > 4 && strings.HasSuffix(w, "ies"):
		return w[:len(w)-3] + "y"
	case len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		return w[:len(w)-1]
	}
	return w
}

// contentWords drops one- and two-letter words (articles, prepositions and
// unit letters carry no meaning to match on), keeping order, without
// repeats.
func contentWords(words []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range words {
		if len([]rune(w)) < 3 || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

func sharedWords(a, b []string) []string {
	in := map[string]bool{}
	for _, w := range b {
		in[w] = true
	}
	var out []string
	for _, w := range a {
		if in[w] {
			out = append(out, w)
		}
	}
	return out
}

func unionWords(a, b []string) map[string]bool {
	u := map[string]bool{}
	for _, w := range a {
		u[w] = true
	}
	for _, w := range b {
		u[w] = true
	}
	return u
}

func trigrams(key string) map[string]bool {
	r := []rune(" " + key + " ")
	out := map[string]bool{}
	for i := 0; i+3 <= len(r); i++ {
		out[string(r[i:i+3])] = true
	}
	return out
}

// dice is the Sørensen–Dice overlap of two trigram sets.
func dice(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	n := 0
	for g := range a {
		if b[g] {
			n++
		}
	}
	return 2 * float64(n) / float64(len(a)+len(b))
}
