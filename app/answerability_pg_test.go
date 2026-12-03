package app

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"google.golang.org/grpc/metadata"

	pb "github.com/cambrian-sh/core/api/proto"
	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/answerability"
	subnetwork "github.com/cambrian-sh/core/internal/substrate/network"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

// ENG-3461 end to end in process: the live ontology the kernel boots with
// (LoadOntology on a migrated Postgres), declarations and annotations written
// through its Apply — a person's apply approves an annotation, an agent's
// leaves it a draft — and check_data_coverage wired by the boot function,
// listed on the chat agent's menu and called through the real
// ToolExecutor.Execute (the path an agent's ExecuteTool takes).
//
// The arguments are what an agent would pull out of a person's question, in
// the person's words; none of them is a declared name. The grades come only
// from the approved synonyms and descriptions in the store, and a later
// approved synonym takes effect on the next call without a restart.
func TestPg_CheckDataCoverage_ThroughTheToolExecutorOverTheLiveOntology(t *testing.T) {
	pool, ctx := pgscratch.Pool(t, "app_answerability", pgscratch.Options{Shadow: true,
		Migrations: []string{"0040_ontology_declarations.sql", "0041_ontology_drafts.sql"}})
	onto, err := LoadOntology(ctx, pool, domain.OntologyDoc{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ann := func(desc string, syns ...string) *domain.Annotation {
		return &domain.Annotation{Description: desc, Synonyms: syns}
	}
	consignment := func(carrier *domain.Annotation) domain.KindSpec {
		return domain.KindSpec{Kind: "consignment", Annotation: ann("goods sent to a buyer in one load", "shipment", "delivery"),
			Predicates: map[string]domain.ValueSpec{
				"transit_days": {Type: "number", Annotation: ann("days from dispatch until the goods arrive", "lead time")},
				"carrier":      {Type: "text", Annotation: carrier},
			}}
	}
	// A person declares two kinds with plain-words meanings and synonyms.
	res, err := onto.Live.Apply(ctx, "", domain.OntologyDoc{
		Kinds: []domain.KindSpec{
			consignment(nil),
			{Kind: "buyer", Predicates: map[string]domain.ValueSpec{"region": {Type: "text"}}},
		},
		Relations: []domain.RelationSpec{{Name: "sent_to", Family: "relation", FromKind: "consignment", ToKind: "buyer",
			Annotation: ann("the buyer a load went to", "recipient")}},
	}, "user:ops-lead", false)
	if err != nil || !res.Applied {
		t.Fatalf("apply: %+v %v", res, err)
	}
	// An agent drafts a synonym on another property: never approved, so it
	// must not cover anything.
	if res, err = onto.Live.Apply(ctx, "", domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: "buyer",
		Predicates: map[string]domain.ValueSpec{"region": {Type: "text", Annotation: ann("sales territory", "territory")}}}}},
		"agent:helper", false); err != nil || !res.Applied {
		t.Fatalf("agent apply: %+v %v", res, err)
	}

	te, err := domain.NewToolExecutor(domain.ToolExecutorControls{Registry: domain.NewInMemoryToolRegistry(),
		Grants: domain.NewInMemoryGrantsStore(), Authz: domain.AllowAllAuthorizer{}}, domain.ToolExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	srv := &subnetwork.Server{ToolExecutor: te}
	wireAnswerability(srv, onto.Live)

	menu, err := srv.ListTools(metadata.NewIncomingContext(ctx, metadata.Pairs("x-agent-id", "chat_agent")), &pb.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(menu.GetTools(), func(d *pb.ToolDescriptor) bool { return d.GetName() == answerability.ToolName }) {
		t.Fatal("check_data_coverage is not on the chat agent's menu")
	}

	grade := func(args string) map[string]map[string]any {
		t.Helper()
		out := te.Execute(context.WithoutCancel(ctx), domain.ToolCallRequest{AgentID: "chat_agent",
			ToolName: answerability.ToolName, ArgsJSON: []byte(args)})
		if out.Denied || out.Error != "" {
			t.Fatalf("%s: denied=%v %s %s", args, out.Denied, out.DenyReason, out.Error)
		}
		if out.SourceClass != domain.SourceOperator {
			t.Errorf("source class %q, want operator", out.SourceClass)
		}
		var m struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(out.ResultJSON, &m); err != nil {
			t.Fatal(err)
		}
		byTerm := map[string]map[string]any{}
		for _, it := range m.Items {
			byTerm[it["term"].(string)] = it
		}
		return byTerm
	}
	first := func(it map[string]any) string {
		cl, _ := it["closest"].([]any)
		if len(cl) == 0 {
			return ""
		}
		return cl[0].(map[string]any)["name"].(string)
	}

	// "How long do my deliveries take to arrive, which hauliers carry them, and
	// what is each recipient's territory and margin?"
	question := `{"entities":["deliveries","recipients","hauliers"],"measures":["lead times","arrive","territory","margin"]}`
	got := grade(question)
	want := map[string]struct{ coverage, first string }{
		"deliveries": {domain.AnswerabilityCovered, "consignment"},
		"recipients": {domain.AnswerabilityCovered, "sent_to"},
		"lead times": {domain.AnswerabilityCovered, "consignment.transit_days"},
		"arrive":     {domain.AnswerabilityPartly, "consignment.transit_days"},
		"territory":  {domain.AnswerabilityNotDeclared, ""}, // the agent's synonym is a draft
		"hauliers":   {domain.AnswerabilityNotDeclared, ""},
		"margin":     {domain.AnswerabilityNotDeclared, ""},
	}
	for term, w := range want {
		it := got[term]
		if it == nil || it["coverage"] != w.coverage || (w.first != "" && first(it) != w.first) {
			t.Errorf("%s: got %v, want %s first %q", term, it, w.coverage, w.first)
		}
	}

	// A person adds a synonym: the next call covers it, no restart; the
	// agent's draft still covers nothing.
	if res, err = onto.Live.Apply(ctx, "", domain.OntologyDoc{Kinds: []domain.KindSpec{consignment(ann("the firm that moves the load", "haulier"))}},
		"user:ops-lead", false); err != nil || !res.Applied {
		t.Fatalf("person apply: %+v %v", res, err)
	}
	after := grade(question)
	if it := after["hauliers"]; it["coverage"] != domain.AnswerabilityCovered || first(it) != "consignment.carrier" {
		t.Errorf("after the person's synonym: %v", it)
	}
	if it := after["territory"]; it["coverage"] == domain.AnswerabilityCovered {
		t.Errorf("a draft synonym covered an item: %v", it)
	}

	// No declarations reader: nothing served.
	off := &subnetwork.Server{ToolExecutor: &domain.ToolExecutor{Registry: domain.NewInMemoryToolRegistry(), Grants: domain.NewInMemoryGrantsStore()}}
	wireAnswerability(off, nil)
	if len(off.ToolExecutor.KernelTools) != 0 {
		t.Error("without declarations check_data_coverage must not be served")
	}
}
