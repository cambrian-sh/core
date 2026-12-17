package kernel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/memory/forget"
	"github.com/cambrian-sh/core/internal/memory/vault"
)

// ENGINE-REQ-46: An erasure request shall reach every registered
// participant, and the engine shall report it complete only when all
// participants confirm.
//
// Given erasure is on and a person's document fed a fact, a triplet and a
// dataset row
// When the data owner erases the document
// Then the fact, the triplet and the dataset row are gone
// And the erasure receipt lists each participant
//
// Real path: the forget service over the composed memory stack's eraser, on a
// migrated Postgres. The document is ingested through the real ingest path.
// Its fact, its KG triplets and its evidence row are written as the fact
// extractor and the triplet batcher write them. The dataset row is a Parquet
// part in the run ledger that names the evidence in its source refs, as the
// dataset snapshot builder records it. The data owner, alice, erases her own
// document.
//
// Scenario: ENGINE-REQ-46 Erasure reaches derived data
func TestPg_ErasureReachesTheFactTheTripletAndTheDatasetRow(t *testing.T) {
	g := newGate(t)
	g.cfg.Execution.Ledger.Enabled = true
	led := NewLedgerStack(g.ctx, g.cfg.Execution.Ledger, g.cfg.Execution.Content, LedgerStackDeps{
		Pool: g.vec.Pool(), Bodies: vault.NewArtifactVault(t.TempDir()), Authorizer: domain.AllowAllAuthorizer{},
	})
	if led == nil {
		t.Fatal("the ledger is on but NewLedgerStack returned nil")
	}
	alice := agentGateCtx("eng411d-alice")
	secret := g.tok("req46")
	doc, chunks := g.ingest(alice, "eng411d-alice", "req46", paragraphs(secret, 2))
	g.seedDerivatives(doc, chunks, g.tok("req46ent"), secret, "")
	ev := string(fixtureEvidenceID("ev-" + doc))
	runID := "req46-build-" + g.stamp
	t.Cleanup(func() {
		_, _ = g.vec.Pool().Exec(context.Background(), `DELETE FROM ledger_entries WHERE run_id = $1`, runID)
	})
	part, err := led.Writer.Record(g.ctx, domain.LedgerRecord{
		Kind: domain.LedgerDatasetPart, Provenance: domain.LedgerProvenance{RunID: runID, StepIndex: -1},
		ToolName: "dataset_snapshot", ArgsJSON: []byte(`{"part":0}`), Writer: domain.AgentPrincipal("dataset-builder"),
		SourceClassifications: [][]string{{"ops"}}, SourceRefs: []string{ev},
		ContentType: "application/vnd.apache.parquet", Body: []byte("PAR1-" + secret),
	})
	if err != nil {
		t.Fatalf("record the dataset part: %v", err)
	}
	gone := func() map[string]int {
		d := g.derivatives(doc, chunks, secret)
		return map[string]int{"fact": d["facts"], "triplet": d["chunk_triplets"],
			"dataset row": g.n(`SELECT count(*) FROM ledger_entries WHERE id = $1`, part.ID)}
	}
	for k, v := range gone() {
		if v == 0 {
			t.Fatalf("seed: no %s before the erase", k)
		}
	}

	rec, err := g.svc.Forget(alice, forget.Request{Selector: domain.ErasureSelector{DocumentIDs: []string{doc}}})
	if err != nil {
		t.Fatalf("the data owner's erase: %v", err)
	}
	for k, v := range gone() {
		if v != 0 {
			t.Errorf("after the erase the %s is still there (%d rows)", k, v)
		}
	}
	for _, p := range []string{"knowledge_items", "chunk_triplets", "ledger_entries", "evidence", "documents", "chunks"} {
		if rec.Counts[p] == 0 {
			t.Errorf("the erasure receipt does not list %s (counts %v)", p, rec.Counts)
		}
	}
}

// ENGINE-REQ-46: An erasure request shall reach every registered
// participant, and the engine shall report it complete only when all
// participants confirm.
//
// Given an erased document
// When a delivery of the document from before the erase is replayed
// Then the tombstone stops it from being stored
//
// Real path: the forget service erases the document; the replay is the
// memory ingest (IngestionManager.ProcessSync) with the delivery's original
// time as its ingest origin, as a replayed signal carries it.
//
// Scenario: ENGINE-REQ-46 Erased data does not come back
func TestPg_ErasedDocumentReplayIsStoppedByItsTombstone(t *testing.T) {
	g := newGate(t)
	alice := agentGateCtx("eng411d-alice")
	secret := g.tok("req46back")
	body := paragraphs(secret, 2)
	deliveredAt := time.Now().UTC()
	doc, chunks := g.ingest(domain.WithIngestOrigin(alice, deliveredAt), "eng411d-alice", "req46back", body)
	rec, err := g.svc.Forget(alice, forget.Request{Selector: domain.ErasureSelector{DocumentIDs: []string{doc}}})
	if err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if n := g.n(`SELECT count(*) FROM memory_erasure_targets WHERE request_id = $1`, rec.RequestID); n == 0 {
		t.Fatal("the erase left no tombstone")
	}
	_, err = g.mem.IngestionManager.ProcessSync(domain.WithIngestOrigin(alice, deliveredAt), domain.ExternalDocument{
		SourceURI: g.uri("req46back"), SourceType: "file_drop", Title: "req46back", Body: body,
		Author: "eng411d-alice", Timestamp: deliveredAt})
	if !errors.Is(err, domain.ErrSourceErased) {
		t.Fatalf("the replayed delivery: err %v, want ErrSourceErased", err)
	}
	for k, v := range g.derivatives(doc, chunks, secret) {
		if v != 0 {
			t.Errorf("the replay stored the document again: %s = %d", k, v)
		}
	}
}
