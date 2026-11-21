package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/memory/vault"
	"github.com/cambrian-sh/core/internal/objects"
	"github.com/cambrian-sh/core/internal/ontology"
	"github.com/cambrian-sh/core/internal/testing/pgscratch"
)

const (
	lcNS    = "ledger-cite-test"
	lcKind  = "lcorder"
	lcAgent = "ledger-cite-analyst"
)

// lcObjectsHandler is a tool that reads one object through the kernel's object
// read seam (authz.ScopedObjects, the production plugin seam) — as of a time
// when the call says so, else current — and answers with its amount. It never
// mentions a citation: the seam cites, the ToolExecutor records.
type lcObjectsHandler struct{ seam domain.Objects }

func (h lcObjectsHandler) Execute(ctx context.Context, call domain.ToolCall) ([]byte, error) {
	var a struct {
		Entity string    `json:"entity"`
		At     time.Time `json:"at"`
		View   string    `json:"view"`
	}
	if err := json.Unmarshal(call.ArgsJSON, &a); err != nil {
		return nil, err
	}
	p := domain.AgentPrincipal(lcAgent)
	var v domain.ObjectView
	var err error
	if a.View != "" {
		v, err = h.seam.GetObjectAsOf(ctx, p, lcNS, a.Entity, domain.ObjectAsOf{At: a.At, View: a.View})
	} else {
		v, err = h.seam.GetObject(ctx, p, lcNS, a.Entity)
	}
	if err != nil {
		return nil, err
	}
	for _, pr := range v.Properties {
		if pr.Property == "amount" {
			return json.Marshal(map[string]any{"entity": v.EntityID, "amount": pr.Value.Number})
		}
	}
	return json.Marshal(map[string]any{"entity": v.EntityID})
}

// ADR-0161 D10 end to end (M1-T11), over the production compositions: the
// ledger (NewLedgerStack: Postgres store + vault, Recorder, enforcing reader,
// ledger_get), the ToolExecutor, the object read seam over the real reader,
// and the event store's typed-row transaction a repair promotion runs in.
//
//  1. A wrong mapping (revision 1, source ingress:shop) wrote order O1's amount
//     as 999. An agent's tool reads O1 as of T1 (view observed) and again
//     current; another reads O2, written by another ingress. Each ledger entry
//     records its read: view, as-of time and the mapping revisions its inputs
//     were written by — stated by the as-of answer, resolved for the current
//     read from O1's rows.
//  2. A source-side deletion of O2's row is not a repair: nothing is marked.
//  3. The mapping is repaired to revision 2 (amount 99): the new row and the
//     superseded retirement of the old one commit in one transaction, and
//     both O1 entries read "inputs repaired" by mapping_revision:2 — through
//     the reader and through ledger_get — while the O2 entry does not.
//  4. as_of(observed, T1) reproduces the cited read (999); as_of(reconstructed,
//     T1) gives the corrected value (99), labelled reconstructed.
//  5. ADR-0161 E5's erasure case (D12, M1-T12): one of the read's inputs (O1's
//     status, its own evidence) is erased through the real ADR-0137 store;
//     as_of(observed, T1) still reproduces the other input exactly and reports
//     the erased one as erased (kind, property, source — never its value), in
//     both views; the retirement history of an erased row goes with it.
func TestPg_E2E_LedgerAsOfCitationsAndInputsRepaired(t *testing.T) {
	pool, ctx := pgscratch.Pool(t, "kernel_ledger_cite_pg_test", pgscratch.Options{Shadow: true,
		Migrations: []string{"0040_ontology_declarations.sql", "0041_ontology_drafts.sql"}})
	clean := func() {
		bg := context.Background()
		for _, q := range []string{
			`DELETE FROM ledger_entries WHERE writer LIKE '%` + lcAgent + `%'`,
			`DELETE FROM typed_row_erasures WHERE namespace_id = $1`,
			`DELETE FROM memory_erasures WHERE principal = 'lc-operator'`,
			`DELETE FROM typed_row_retirement_log WHERE namespace_id = $1`,
			`DELETE FROM typed_row_retirements WHERE namespace_id = $1`,
			`DELETE FROM observations WHERE namespace_id = $1`,
			`DELETE FROM entities WHERE namespace_id = $1`,
			`DELETE FROM evidence WHERE namespace_id = $1`,
			`DELETE FROM objects_` + lcKind + ` WHERE namespace_id = $1`,
		} {
			if _, err := pool.Exec(bg, q, lcNS); err != nil {
				_, _ = pool.Exec(bg, q) // the ledger statement takes no argument; a missing object table is fine
			}
		}
	}
	clean()
	t.Cleanup(clean)
	onto, err := ontology.Load(ctx, pool, domain.OntologyDoc{Kinds: []domain.KindSpec{{Kind: lcKind, Table: true,
		Predicates: map[string]domain.ValueSpec{"amount": {Type: "number"}, "status": {Type: "text"}}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	events := postgres.NewPgEventStore(pool, onto)
	seam := authz.ScopedObjects(domain.AllowAllAuthorizer{}, objects.NewReader(pool, onto, onto), slog.Default())

	evidence := func(name, source string) domain.EvidenceID {
		id := fixtureEvidenceID(name)
		if _, err := pool.Exec(ctx, `INSERT INTO evidence (id, namespace_id, source_id, source_key, content_hash, classification, parties)
			VALUES (evidence_id_key($1),$2,$3,$4,'sha256:test','{}','{}')`, string(id), lcNS, source, name); err != nil {
			t.Fatal(err)
		}
		return id
	}
	observe := func(w domain.TypedRowWriter, entity string, amount float64, ev domain.EvidenceID, ref string, rev int) {
		if _, err := w.RecordObservation(ctx, domain.Observation{NamespaceID: lcNS, EntityID: entity, Predicate: "amount",
			Value: domain.StatementValue{Type: "number", Number: amount, Predicate: "amount"}, OccurredAt: time.Now().UTC().Add(-time.Hour),
			EvidenceID: ev, SourceRef: ref, TypedRowClocks: domain.TypedRowClocks{MappingRevision: rev, SourceRevision: "h1"}}); err != nil {
			t.Fatal(err)
		}
	}
	o1, o2 := lcKind+"/O1", lcKind+"/O2"
	ev1 := evidence("lc-ev-1", "ingress:shop")
	ev2 := evidence("lc-ev-2", "ingress:crm")
	r1Ref := "shop/O1:" + o1 + ":amount@r1#h1"
	o2Ref := "crm/O2:" + o2 + ":amount@r4#h1"
	observe(events, o1, 999, ev1, r1Ref, 1)
	observe(events, o2, 5, ev2, o2Ref, 4)
	ev3 := evidence("lc-ev-3", "ingress:shop")
	statusRef := "shop/O1:" + o1 + ":status@r1#h1"
	if _, err := events.RecordObservation(ctx, domain.Observation{NamespaceID: lcNS, EntityID: o1, Predicate: "status",
		Value: domain.StatementValue{Type: "text", Text: "open", Predicate: "status"}, OccurredAt: time.Now().UTC().Add(-time.Hour),
		EvidenceID: ev3, SourceRef: statusRef, TypedRowClocks: domain.TypedRowClocks{MappingRevision: 1, SourceRevision: "h1"}}); err != nil {
		t.Fatal(err)
	}
	var t1 time.Time
	if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&t1); err != nil {
		t.Fatal(err)
	}

	led := NewLedgerStack(ctx, config.LedgerConfig{Enabled: true}, config.ContentConfig{},
		LedgerStackDeps{Pool: pool, Bodies: vault.NewArtifactVault(t.TempDir()), Authorizer: domain.AllowAllAuthorizer{}})
	if led == nil {
		t.Fatal("ledger enabled but NewLedgerStack returned nil (migration 0075 applied?)")
	}
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: "read_order", ClassificationTags: []string{"scope-ops"}, Effects: []domain.ToolEffect{domain.EffectRead}})
	grants := domain.NewInMemoryGrantsStore()
	grants.Set(lcAgent, []domain.ToolGrant{{Tool: "read_order"}})
	exec, err := domain.NewToolExecutor(domain.ToolExecutorControls{Registry: reg, Grants: grants, Authz: domain.AllowAllAuthorizer{}},
		domain.ToolExecutor{Handler: lcObjectsHandler{seam: seam}, Ledger: led.Writer})
	if err != nil {
		t.Fatal(err)
	}
	toolCtx := domain.WithLedgerProvenance(ctx, domain.LedgerProvenance{ConversationID: "lc-conv", TurnID: "lc-turn", StepIndex: -1})
	call := func(args string) string {
		t.Helper()
		out := exec.Execute(toolCtx, domain.ToolCallRequest{AgentID: lcAgent, ToolName: "read_order", ArgsJSON: []byte(args)})
		if out.Denied || out.Error != "" {
			t.Fatalf("read_order %s: %+v", args, out)
		}
		return string(out.ResultJSON)
	}
	if got := call(fmt.Sprintf(`{"entity":%q,"at":%q,"view":"observed"}`, o1, t1.Format(time.RFC3339Nano))); got != `{"amount":999,"entity":"`+o1+`"}` {
		t.Fatalf("as-of read under the wrong mapping = %s", got)
	}
	call(fmt.Sprintf(`{"entity":%q}`, o1))
	call(fmt.Sprintf(`{"entity":%q}`, o2))

	bypass := domain.WithScope(ctx, &domain.TagPredicate{Bypass: true})
	entries, err := led.Reader.Find(bypass, domain.LedgerQuery{ConversationID: "lc-conv", ToolName: "read_order"})
	if err != nil || len(entries) != 3 {
		t.Fatalf("ledger entries: %d (%v)", len(entries), err)
	}
	byArgs := map[string]domain.LedgerEntry{}
	for _, e := range entries {
		var a struct {
			Entity string `json:"entity"`
			View   string `json:"view"`
		}
		_ = json.Unmarshal(e.Args, &a)
		byArgs[a.Entity+"|"+a.View] = e
	}
	asOf, cur1, cur2 := byArgs[o1+"|observed"], byArgs[o1+"|"], byArgs[o2+"|"]
	shopR1 := []domain.LedgerCitedRevision{{Source: "ingress:shop", Revision: 1}}
	for name, e := range map[string]domain.LedgerEntry{"as-of": asOf, "current": cur1} {
		if len(e.Citations) != 1 {
			t.Fatalf("%s read of O1: citations = %+v, want one", name, e.Citations)
		}
		c := e.Citations[0]
		if c.Read != domain.CitedReadGetObject || c.Namespace != lcNS || c.View != domain.ObjectViewObserved ||
			!reflect.DeepEqual(c.EntityIDs, []string{o1}) || !reflect.DeepEqual(c.MappingRevisions, shopR1) {
			t.Fatalf("%s read of O1: citation = %+v, want get_object observed of O1 citing ingress:shop r1", name, c)
		}
		if e.InputsRepaired != nil {
			t.Fatalf("%s read of O1 marked before any repair: %+v", name, e.InputsRepaired)
		}
	}
	if c := asOf.Citations[0]; !c.At.Equal(t1.UTC().Truncate(time.Microsecond)) && !c.At.Equal(t1.UTC()) || c.Bound != domain.ObjectBoundPoint {
		t.Fatalf("as-of citation time/bound = %s/%q, want %s/point", c.At, c.Bound, t1)
	}
	if c := cur1.Citations[0]; c.At.Before(t1) || c.Bound != "" {
		t.Fatalf("current citation = %+v, want observed at the read time (after %s), no bound", c, t1)
	}

	// 2. A source-side deletion is not a mapping repair.
	if _, err := events.RetireRows(ctx, lcNS, []string{o2Ref}, domain.RetireSourceDeleted, "lc-tombstone"); err != nil {
		t.Fatal(err)
	}
	if e, _ := led.Reader.Get(bypass, cur2.ID); e == nil || e.InputsRepaired != nil {
		t.Fatalf("a source_deleted retirement marked the O2 entry: %+v", e)
	}

	// 3. The repair: revision 2 written and revision 1 retired as superseded in
	// one typed-row transaction, as the promotion runs it.
	if err := events.InTypedRowTx(ctx, func(ctx context.Context, tx domain.TypedRowTx) error {
		observe(tx, o1, 99, ev1, "shop/O1:"+o1+":amount@r2#h1", 2)
		_, err := tx.RetireRows(ctx, lcNS, []string{r1Ref}, domain.RetireSuperseded, "mapping_revision:2")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"as-of": asOf.ID, "current": cur1.ID} {
		e, err := led.Reader.Get(bypass, id)
		if err != nil || e == nil {
			t.Fatalf("%s entry: %v %v", name, e, err)
		}
		if e.InputsRepaired == nil || e.InputsRepaired.By != "mapping_revision:2" || e.InputsRepaired.At.IsZero() {
			t.Fatalf("%s read of O1 after the repair: inputs_repaired = %+v, want by mapping_revision:2", name, e.InputsRepaired)
		}
	}
	if e, _ := led.Reader.Get(bypass, cur2.ID); e == nil || e.InputsRepaired != nil {
		t.Fatalf("the repair of ingress:shop marked the O2 entry (ingress:crm): %+v", e)
	}
	// ledger_get shows both the citation and the mark.
	var getTool domain.KernelTool
	for _, kt := range led.Tools {
		if kt.Spec().Name == "ledger_get" {
			getTool = kt
		}
	}
	raw, err := getTool.Call(bypass, domain.KernelToolCall{AgentID: lcAgent, ArgsJSON: []byte(`{"id":"` + asOf.ID + `"}`)})
	if err != nil {
		t.Fatal(err)
	}
	var shown struct {
		Citations      []domain.LedgerReadCitation  `json:"citations"`
		InputsRepaired *domain.LedgerInputsRepaired `json:"inputs_repaired"`
	}
	if err := json.Unmarshal(raw, &shown); err != nil {
		t.Fatal(err)
	}
	if len(shown.Citations) != 1 || !reflect.DeepEqual(shown.Citations[0].MappingRevisions, shopR1) || shown.InputsRepaired == nil {
		t.Fatalf("ledger_get = %s, want the citation (ingress:shop r1) and inputs_repaired", raw)
	}

	// 4. The cited read is reproducible; the corrected value is labelled.
	at := asOf.Citations[0].At
	read := func(view string) (domain.ObjectView, map[string]domain.ObjectProperty) {
		t.Helper()
		v, err := seam.GetObjectAsOf(ctx, domain.SystemPrincipal, lcNS, o1, domain.ObjectAsOf{At: at, View: view})
		if err != nil {
			t.Fatalf("as_of(%s) at the cited time: %v", view, err)
		}
		props := map[string]domain.ObjectProperty{}
		for _, p := range v.Properties {
			props[p.Property] = p
		}
		return v, props
	}
	if _, props := read(domain.ObjectViewObserved); props["amount"].Value.Number != 999 || props["status"].Value.Text != "open" {
		t.Fatalf("as_of(observed) at the cited time = %+v, want the cited 999 and open", props)
	}
	rec, props := read(domain.ObjectViewReconstructed)
	if props["amount"].Value.Number != 99 || props["amount"].MappingRevision != 2 || rec.AsOf == nil || rec.AsOf.View != domain.ObjectViewReconstructed {
		t.Fatalf("as_of(reconstructed) at the cited time = %+v %+v, want 99 from revision 2, labelled reconstructed", props, rec.AsOf)
	}

	// 5. Erase one input of the cited read (its evidence; the selector is the
	// evidence's source key) and re-read.
	if _, err := events.RetireRows(ctx, lcNS, []string{statusRef}, domain.RetireSourceDeleted, "lc-tomb"); err != nil {
		t.Fatal(err)
	}
	if _, err := events.ReinstateRows(ctx, lcNS, []string{statusRef}); err != nil {
		t.Fatal(err)
	}
	eraser := postgres.NewPgErasureStore(postgres.NewPgDocumentLifecycle(postgres.NewPgKnowledgeStore(pool, onto)))
	if _, err := eraser.Erase(ctx, domain.ErasureRequest{Principal: "lc-operator", PrincipalKind: domain.ErasureByOperator,
		Reason: domain.ErasureReasonCompliance, Selector: domain.ErasureSelector{DocumentIDs: []string{"lc-ev-3"}}}); err != nil {
		t.Fatal(err)
	}
	wantErased := []domain.ObjectErasedInput{{Kind: "observation", Property: "status", Source: "ingress:shop", MappingRevision: 1}}
	for _, view := range []string{domain.ObjectViewObserved, domain.ObjectViewReconstructed} {
		v, props := read(view)
		if _, ok := props["status"]; ok {
			t.Fatalf("as_of(%s) still shows the erased status: %+v", view, props)
		}
		var got []domain.ObjectErasedInput
		for _, in := range v.ErasedInputs {
			if in.ErasedAt.IsZero() || in.AppliedAt.After(at) || in.LearnedAt.After(at) {
				t.Fatalf("as_of(%s) erased input clocks: %+v (T=%s)", view, in, at)
			}
			got = append(got, domain.ObjectErasedInput{Kind: in.Kind, Property: in.Property, Source: in.Source, MappingRevision: in.MappingRevision})
		}
		if !reflect.DeepEqual(got, wantErased) {
			t.Fatalf("as_of(%s) erased inputs = %+v, want %+v", view, got, wantErased)
		}
	}
	if _, props := read(domain.ObjectViewObserved); props["amount"].Value.Number != 999 {
		t.Fatalf("the surviving cited input changed: %+v", props)
	}
	var history int
	// The retirement tables key on the identity's parts (ADR-0147 D17): the
	// ref is rendered from them.
	const retiredRef = `base_ref || CASE WHEN mapping_revision > 0 THEN '@r' || mapping_revision || COALESCE('#' || COALESCE(NULLIF(encode(source_revision_key, 'hex'), ''), NULLIF(source_revision_text, '')), '') ELSE '' END`
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM typed_row_retirement_log WHERE namespace_id = $1 AND `+retiredRef+` = $2)
		+ (SELECT count(*) FROM typed_row_retirements WHERE namespace_id = $1 AND `+retiredRef+` = $2)`, lcNS, statusRef).Scan(&history); err != nil || history != 0 {
		t.Fatalf("the erased row's retirement history survived: %d rows (%v)", history, err)
	}
	var leaked int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM typed_row_erasures WHERE namespace_id = $1
		AND (property = 'open' OR entity_id LIKE '%lc-ev-3%' OR source LIKE '%open%')`, lcNS).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("the erasure trace kept erased content: %d rows (%v)", leaked, err)
	}
}
