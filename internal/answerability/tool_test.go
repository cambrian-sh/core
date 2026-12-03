package answerability

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

type fixedDecl struct {
	doc domain.OntologyDoc
	ns  []string
}

func (f *fixedDecl) Current(ns string) *domain.OntologySnapshot {
	f.ns = append(f.ns, ns)
	return &domain.OntologySnapshot{Doc: f.doc}
}

func approved(desc string, syns ...string) *domain.Annotation {
	at := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	return &domain.Annotation{Description: desc, Synonyms: syns, ApprovedBy: "user:op", ApprovedAt: &at,
		Scan: &domain.AnnotationScan{Verdict: domain.AnnotationScanClean}}
}

func newTestTool(t *testing.T, decl Declarations) domain.KernelTool {
	t.Helper()
	tl, err := New(decl)
	if err != nil {
		t.Fatal(err)
	}
	return tl
}

func TestNew_RefusesNoDeclarations(t *testing.T) {
	if _, err := New(nil); err == nil {
		t.Fatal("want an error without declarations")
	}
}

func TestSpec_IsAReadAndCarriesNoIDs(t *testing.T) {
	s := newTestTool(t, &fixedDecl{}).Spec()
	if s.Name != ToolName || len(s.Effects) != 1 || s.Effects[0] != domain.EffectRead || !json.Valid(s.Schema) {
		t.Fatalf("spec: %+v", s)
	}
	id := regexp.MustCompile(`\b(ADR|ENG|T)-\d`)
	if id.MatchString(s.Description) || id.MatchString(string(s.Schema)) {
		t.Fatalf("agent-facing text carries an id: %s", s.Description)
	}
	if src, ok := newTestTool(t, &fixedDecl{}).(domain.KernelToolSource); !ok || src.ResultSource() != domain.SourceOperator {
		t.Fatal("the result is the deployment's declarations: source class operator")
	}
}

func call(t *testing.T, tl domain.KernelTool, args string) (map[string]any, error) {
	t.Helper()
	out, err := tl.Call(context.Background(), domain.KernelToolCall{AgentID: "chat_agent", ArgsJSON: []byte(args)})
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	return m, nil
}

func TestCall_GradesEntitiesAndMeasures(t *testing.T) {
	decl := &fixedDecl{doc: domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: "consignment",
		Annotation: approved("goods sent in one load", "shipment"),
		Predicates: map[string]domain.ValueSpec{"transit_days": {Type: "number", Annotation: approved("days on the road", "lead time")}}}}}}
	tl := newTestTool(t, decl)
	m, err := call(t, tl, `{"entities":["shipments"],"measures":["lead time","road days","margin"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(decl.ns) != 1 || decl.ns[0] != "" {
		t.Fatalf("reads the default namespace: %v", decl.ns)
	}
	items := m["items"].([]any)
	got := map[string]string{}
	for _, it := range items {
		i := it.(map[string]any)
		got[i["term"].(string)] = i["coverage"].(string) + "/" + i["role"].(string)
	}
	want := map[string]string{"shipments": "covered/entity", "lead time": "covered/measure",
		"road days": "partly_covered/measure", "margin": "not_declared/measure"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %s want %s", k, got[k], v)
		}
	}
	sum := m["summary"].(map[string]any)
	if sum["covered"].(float64) != 2 || sum["partly_covered"].(float64) != 1 || sum["not_declared"].(float64) != 1 {
		t.Errorf("summary: %v", sum)
	}
	if !strings.Contains(m["note"].(string), "say so plainly") {
		t.Errorf("note: %v", m["note"])
	}
}

func TestCall_RefusesBadArguments(t *testing.T) {
	tl := newTestTool(t, &fixedDecl{})
	many := `{"entities":[` + strings.TrimSuffix(strings.Repeat(`"x",`, MaxItems+1), ",") + `]}`
	for _, args := range []string{`{}`, `{"entities":["  "]}`, `{"question":"x"}`, `[1]`, many} {
		if _, err := call(t, tl, args); err == nil || !strings.HasPrefix(err.Error(), ToolName+":") {
			t.Errorf("%s: want a refusal, got %v", args, err)
		}
	}
}
