// Package answerability is the agent-facing check of whether the declared
// ontology covers what a question names (ENG-3461; owner decision 2026-12-03:
// a core tool, always on, the premium catalogue reusing the matcher later).
//
// It is a kernel tool (domain.KernelTool, the company_records pattern): on
// every agent's menu, no grant, because it changes nothing and reads only
// declarations — the kinds, their properties, the relations and their
// person-approved annotations — never a record. The grading is the pure
// domain.GradeAnswerability, which reads the declarations through ForAgents,
// so a draft annotation never makes an item covered.
//
// ADVISORY. It answers with a grade per item and the closest declared names;
// it blocks nothing and gates no answer. The chat agent's prompt (chat_agent
// v8, rules-single-agent) tells it to call this before answering from data and
// to say plainly what is not covered.
//
// Wired by app/answerability.go over the live ontology.
package answerability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/cambrian-sh/core/domain"
)

// ToolName is the tool's reserved name (kernel tools resolve before the registry).
const ToolName = "check_data_coverage"

// MaxItems bounds the items one call grades: a question names a handful of
// things, and the bound keeps a call's answer small.
const MaxItems = 20

// Declarations is the slice of the live ontology the tool reads
// (internal/ontology.Ontology, domain.Ontology).
type Declarations interface {
	Current(namespace string) *domain.OntologySnapshot
}

// New returns the tool over the live declarations, or an error when there are
// none to read (a tool on the menu that can only fail would teach the model
// it does not work).
func New(decl Declarations) (domain.KernelTool, error) {
	if decl == nil {
		return nil, errors.New("check_data_coverage: the ontology declarations are required")
	}
	return &tool{decl: decl}, nil
}

type tool struct{ decl Declarations }

// Spec is the menu entry, written for the calling model: when to call it as
// much as how.
func (t *tool) Spec() domain.SystemTool {
	return domain.SystemTool{
		Name: ToolName,
		Description: "Check whether the organisation's declared data covers a question before you answer it " +
			"from data. Pass the things the question is about (entities, e.g. customers, shipments) and what it " +
			"asks to know or measure about them (measures, e.g. delivery delay, unit price), in the question's own " +
			"words. Each item comes back covered (a declared name or an approved synonym), partly_covered (it " +
			"shares words with a declared name, or an approved description mentions it) or not_declared, with the " +
			"closest declared names: a kind, a property written as kind.property, or a relation, and their approved " +
			"meaning. Use the declared names it returns to look the data up. When an item is partly covered or not " +
			"declared, tell the person plainly what the data does not cover and what the closest declared data is, " +
			"instead of guessing or answering from general knowledge. It reads declarations only, never records: a " +
			"covered item may still have no values you may read. Advisory: it never blocks an answer.",
		Schema: []byte(`{"type":"object","properties":{` +
			`"entities":{"type":"array","maxItems":20,"items":{"type":"string"},"description":"the things the question is about, in its own words"},` +
			`"measures":{"type":"array","maxItems":20,"items":{"type":"string"},"description":"what the question asks to know or measure about them, in its own words"}},` +
			`"additionalProperties":false}`),
		Effects: []domain.ToolEffect{domain.EffectRead},
	}
}

type args struct {
	Entities []string `json:"entities"`
	Measures []string `json:"measures"`
}

// Call grades the items against the default namespace's live declarations.
func (t *tool) Call(ctx context.Context, call domain.KernelToolCall) ([]byte, error) {
	// Declarations only: no record, no connected source's content.
	domain.ReportContentSources(ctx, false)
	var a args
	raw := call.ArgsJSON
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return nil, fmt.Errorf("%s: arguments must be an object with entities and measures, lists of words: %v", ToolName, err)
	}
	terms := make([]domain.AnswerabilityTerm, 0, len(a.Entities)+len(a.Measures))
	for _, e := range a.Entities {
		terms = append(terms, domain.AnswerabilityTerm{Text: e, Role: domain.AnswerabilityEntity})
	}
	for _, m := range a.Measures {
		terms = append(terms, domain.AnswerabilityTerm{Text: m, Role: domain.AnswerabilityMeasure})
	}
	n := 0
	for _, term := range terms {
		if strings.TrimSpace(term.Text) != "" {
			n++
		}
	}
	if n == 0 {
		return nil, fmt.Errorf("%s: pass at least one entity or measure from the question", ToolName)
	}
	if n > MaxItems {
		return nil, fmt.Errorf("%s: at most %d items per call; pass the ones the question turns on", ToolName, MaxItems)
	}
	var doc domain.OntologyDoc
	if snap := t.decl.Current(""); snap != nil {
		doc = snap.Doc
	}
	grades := domain.GradeAnswerability(doc, terms, 0)
	counts := map[string]int{domain.AnswerabilityCovered: 0, domain.AnswerabilityPartly: 0, domain.AnswerabilityNotDeclared: 0}
	for _, g := range grades {
		counts[g.Grade]++
	}
	out := map[string]any{
		"items":   grades,
		"summary": counts,
	}
	if counts[domain.AnswerabilityPartly]+counts[domain.AnswerabilityNotDeclared] > 0 {
		out["note"] = "some items are not fully covered by the declared data: say so plainly in your answer, " +
			"name the closest declared data, and do not fill the gap from general knowledge"
	} else {
		out["note"] = "every item is declared; look the values up with the declared names"
	}
	return json.Marshal(out)
}

// ResultSource implements domain.KernelToolSource (ENG-531): the result is the
// organisation's declarations and the descriptions a person approved —
// configuration the deployment's people authored, never ingested content.
func (t *tool) ResultSource() domain.SourceClass { return domain.SourceOperator }
