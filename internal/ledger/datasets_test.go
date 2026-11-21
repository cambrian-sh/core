package ledger

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// ADR-0165 D2/D5/D6 (M4-T2, ENG-2376): the dataset and model kinds are recorded
// through the same Recorder — classified from their inputs, kept whole, given the
// datasets retention class — and only the platform can mark a part platform-only.

func datasetRec(kind domain.LedgerKind, body []byte) domain.LedgerRecord {
	return domain.LedgerRecord{
		Kind: kind, Provenance: domain.LedgerProvenance{RunID: "build-1", StepIndex: -1},
		ToolName: "dataset_builder", ArgsJSON: []byte(`{"path":"scrap-part-0001.parquet"}`),
		Writer:      domain.AgentPrincipal("dataset-builder"),
		ContentType: "application/vnd.apache.parquet", Body: body,
	}
}

func TestRecorder_DatasetKindsKeptWholeAndCappedAtTheVaultCeiling(t *testing.T) {
	st := newMem()
	r := NewRecorder(st, domain.AllowAllAuthorizer{}, RecorderConfig{MaxEntryBytes: 16, MaxArtifactBytes: 64, Retention: time.Hour})
	body := bytes.Repeat([]byte("PAR1"), 10) // 40 bytes: over the entry cap, under the part cap
	for _, k := range []domain.LedgerKind{domain.LedgerDatasetPart, domain.LedgerDatasetManifest, domain.LedgerModelVersion} {
		e, err := r.Record(context.Background(), datasetRec(k, body))
		if err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		got := st.rows[e.ID]
		if got.Truncated || !bytes.Equal(got.Body, body) || got.Kind != k {
			t.Fatalf("%s: truncated=%v body=%d — a dataset/model entry is kept whole", k, got.Truncated, len(got.Body))
		}
	}
	_, err := r.Record(context.Background(), datasetRec(domain.LedgerDatasetPart, bytes.Repeat([]byte("x"), 65)))
	if !errors.Is(err, domain.ErrArtifactTooLarge) {
		t.Fatalf("a part over the cap must be refused by name (the builder splits it), got %v", err)
	}
}

func TestRecorder_DatasetRetentionClass(t *testing.T) {
	st := newMem()
	r := NewRecorder(st, domain.AllowAllAuthorizer{}, RecorderConfig{Retention: time.Hour})
	part, err := r.Record(context.Background(), datasetRec(domain.LedgerDatasetPart, []byte("PAR1")))
	if err != nil {
		t.Fatal(err)
	}
	if got := st.rows[part.ID].ExpiresAt; !got.Equal(domain.LedgerNoExpiry) {
		t.Fatalf("retention 0 keeps a dataset part until erased; expires %v", got)
	}
	tool, _ := r.Record(context.Background(), domain.LedgerRecord{Kind: domain.LedgerToolResult, Provenance: prov,
		ToolName: "t", Writer: domain.AgentPrincipal("w"), Body: []byte("x")})
	if got := st.rows[tool.ID]; got.ExpiresAt.Sub(got.CreatedAt) != time.Hour {
		t.Fatalf("a tool result keeps the ledger retention, got %v", got.ExpiresAt.Sub(got.CreatedAt))
	}
	n, _ := st.PurgeExpired(context.Background(), time.Now().Add(10*365*24*time.Hour))
	if _, ok := st.rows[part.ID]; !ok || n != 1 {
		t.Fatalf("purge removed the kept dataset part (purged %d)", n)
	}

	r2 := NewRecorder(newMem(), domain.AllowAllAuthorizer{}, RecorderConfig{Retention: time.Hour, DatasetRetention: 48 * time.Hour})
	mv, err := r2.Record(context.Background(), datasetRec(domain.LedgerModelVersion, []byte(`{"model":"m@1"}`)))
	if err != nil {
		t.Fatal(err)
	}
	if mv.ExpiresAt.Sub(mv.CreatedAt) != 48*time.Hour {
		t.Fatalf("model_version follows execution.datasets.retention_hours, got %v", mv.ExpiresAt.Sub(mv.CreatedAt))
	}
}

func TestRecorder_DatasetClassifiedFromItsInputs(t *testing.T) {
	st := newMem()
	r := NewRecorder(st, domain.AllowAllAuthorizer{}, RecorderConfig{Retention: time.Hour})
	rec := datasetRec(domain.LedgerDatasetPart, []byte("PAR1-rows"))
	rec.SourceClassifications = [][]string{{"ops"}, {"quality"}}
	rec.SourceRefs = []string{"ev_7d4c2b1a-0000-4000-8000-000000000001"}
	e, err := r.Record(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	got := st.rows[e.ID]
	if !slices.Contains(got.Tags, "ops") || !slices.Contains(got.Tags, "quality") {
		t.Fatalf("a part is classified with the union of its inputs' classes, got %v", got.Tags)
	}
	if len(got.SourceTags) != 2 || !slices.Contains(got.SourceRefs, "ev_7d4c2b1a-0000-4000-8000-000000000001") {
		t.Fatalf("inputs gate reads and join the erase: source tags %v, refs %v", got.SourceTags, got.SourceRefs)
	}
}

func TestRecorder_PlatformOnlyIsKernelStampedOnly(t *testing.T) {
	st := newMem()
	r := NewRecorder(st, domain.AllowAllAuthorizer{}, RecorderConfig{Retention: time.Hour})
	ctx := context.Background()

	held := datasetRec(domain.LedgerDatasetPart, []byte("PAR1-labels"))
	held.PlatformOnly = true
	e, err := r.Record(ctx, held)
	if err != nil {
		t.Fatal(err)
	}
	if !domain.LedgerEntryPlatformOnly(st.rows[e.ID]) {
		t.Fatalf("a platform-only part carries the mark, tags %v", st.rows[e.ID].Tags)
	}

	// A writer that asks for the tag in its hint does not get it.
	asked := domain.LedgerRecord{Kind: domain.LedgerArtifact, Provenance: prov, ToolName: "upload",
		Writer: domain.AgentPrincipal("w"), ClassificationHint: []string{"ops", domain.LedgerTagPlatformOnly}, Body: []byte("a")}
	a, err := r.Record(ctx, asked)
	if err != nil {
		t.Fatal(err)
	}
	if domain.LedgerEntryPlatformOnly(st.rows[a.ID]) {
		t.Fatalf("a requested platform-only tag was honoured: %v", st.rows[a.ID].Tags)
	}

	// An entry built from a platform-only part does not inherit the mark.
	out := domain.LedgerRecord{Kind: domain.LedgerStepOutput, Provenance: domain.LedgerProvenance{RunID: "score-1", StepIndex: 0},
		Writer: domain.AgentPrincipal("w"), DerivedFrom: []string{e.ID}, Body: []byte(`{"auc":0.7}`)}
	o, err := r.Record(ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	if domain.LedgerEntryPlatformOnly(st.rows[o.ID]) {
		t.Fatalf("a derived entry inherited the platform-only mark: %v", st.rows[o.ID].Tags)
	}

	// The mark is for dataset parts and manifests only.
	bad := datasetRec(domain.LedgerModelVersion, []byte("m"))
	bad.PlatformOnly = true
	if _, err := r.Record(ctx, bad); err == nil {
		t.Fatal("platform-only on a model_version must be refused")
	}
}
