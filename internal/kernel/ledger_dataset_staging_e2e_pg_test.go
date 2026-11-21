package kernel

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/infrastructure/postgres"
	"github.com/cambrian-sh/core/internal/memory/vault"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

// ADR-0165 D2/D5 end to end (M4-T2, ENG-2376), through the production ledger
// composition (NewLedgerStack: Postgres store + artifact vault + Recorder +
// enforcing reader) and the real stager:
//   - migration 0084 admits dataset_part / dataset_manifest / model_version;
//   - a part is classified from its inputs, kept whole and kept until erased
//     (execution.datasets.retention_hours 0);
//   - a part far over the staged-input copy cap is staged by a hard link to its
//     vault file (os.SameFile), never copied; the link goes with the call folder
//     and the vault file stays;
//   - a platform-only part is refused for the (agent-parameterised) call and
//     nothing is left on disk.
//
// Requires PG_TEST_DSN.
func TestPg_StagedDatasetPartIsLinked(t *testing.T) {
	cfg := pgTestConfig(t)
	cfg.Execution.Ledger.Enabled = true
	ctx := context.Background()
	vec, err := postgres.NewPgVectorAdapter(ctx, cfg)
	if err != nil {
		t.Fatalf("NewPgVectorAdapter: %v", err)
	}
	t.Cleanup(vec.Close)
	pool := vec.Pool()
	base := t.TempDir() // vault and staging root on one volume, so the hard link is possible
	vaultDir := filepath.Join(base, "vault")
	led := NewLedgerStack(ctx, cfg.Execution.Ledger, cfg.Execution.Content, LedgerStackDeps{
		Pool: pool, Bodies: vault.NewArtifactVault(vaultDir), Authorizer: domain.AllowAllAuthorizer{},
		DatasetRetention: config.DatasetsConfig{}.Retention(),
	})
	if led == nil {
		t.Fatal("ledger enabled but NewLedgerStack returned nil")
	}
	stamp := strings.ReplaceAll(time.Now().UTC().Format("150405.000000"), ".", "")
	runID := "m4t2-build-" + stamp
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM ledger_entries WHERE run_id = $1`, runID) })

	record := func(kind domain.LedgerKind, name string, body []byte, platformOnly bool) domain.LedgerEntry {
		t.Helper()
		e, err := led.Writer.Record(ctx, domain.LedgerRecord{
			Kind: kind, Provenance: domain.LedgerProvenance{RunID: runID, StepIndex: -1},
			ToolName: "dataset_builder", ArgsJSON: []byte(`{"path":"` + name + `"}`),
			Writer:                domain.AgentPrincipal("dataset-builder"),
			SourceClassifications: [][]string{{"ops"}},
			SourceRefs:            []string{"ev_3f2a9c10-1b2c-4d3e-8f40-5a6b7c8d9e01"},
			PlatformOnly:          platformOnly,
			ContentType:           "application/vnd.apache.parquet", Body: body,
		})
		if err != nil {
			t.Fatalf("record %s: %v", kind, err)
		}
		return e
	}
	partBody := bytes.Repeat([]byte("PAR1-row-group;"), 4096) // ~60 KiB, over the 1 KiB copy cap below
	part := record(domain.LedgerDatasetPart, "scrap-line3-part-0001.parquet", partBody, false)
	held := record(domain.LedgerDatasetPart, "holdout-labels.parquet", []byte("PAR1-labels"), true)
	manifest := record(domain.LedgerDatasetManifest, "manifest.json", []byte(`{"parts":["`+part.ID+`"]}`), false)
	model := record(domain.LedgerModelVersion, "model.json", []byte(`{"model":"scrap@1"}`), false)

	linker, ok := led.Reader.(domain.LedgerBodyLinker)
	if !ok {
		t.Fatal("the enforced ledger reader does not offer link staging")
	}
	scope := domain.WithScope(ctx, &domain.TagPredicate{AnyOfClauses: [][]string{{"ops"}}})
	for _, e := range []domain.LedgerEntry{part, held, manifest, model} {
		got, err := linker.GetMeta(scope, e.ID)
		if err != nil || got == nil {
			t.Fatalf("%s %s not readable back: %v", e.Kind, e.ID, err)
		}
		if got.Kind != e.Kind || got.Truncated || !got.ExpiresAt.Equal(domain.LedgerNoExpiry) ||
			!slices.Contains(got.Tags, "ops") || len(got.SourceRefs) != 1 {
			t.Fatalf("%s round trip: kind %s truncated %v expires %v tags %v refs %v", e.Kind, got.Kind, got.Truncated, got.ExpiresAt, got.Tags, got.SourceRefs)
		}
	}
	heldMeta, _ := linker.GetMeta(scope, held.ID)
	if !domain.LedgerEntryPlatformOnly(*heldMeta) {
		t.Fatalf("the held-back part lost its platform-only mark: %v", heldMeta.Tags)
	}
	partMeta, _ := linker.GetMeta(scope, part.ID)

	stager := stagedinputs.New(stagedinputs.Config{Root: filepath.Join(base, "staged"), MaxTotalBytes: 1 << 10}, led.Reader)
	call, err := stager.Stage(scope, domain.StageRequest{Inputs: []string{part.ID}})
	if err != nil {
		t.Fatalf("a dataset part over the copy cap must be staged by link: %v", err)
	}
	dir, _ := call.Meta()[domain.StagedInputsMetaDir].(string)
	staged := filepath.Join(filepath.FromSlash(dir), "scrap-line3-part-0001.parquet")
	sInfo, err := os.Stat(staged)
	if err != nil {
		t.Fatalf("staged part: %v", err)
	}
	vaultFile := filepath.Join(vaultDir, partMeta.BodyHash)
	vInfo, err := os.Stat(vaultFile)
	if err != nil {
		t.Fatalf("vault file: %v", err)
	}
	if !os.SameFile(sInfo, vInfo) {
		if l, _ := os.Lstat(staged); l == nil || l.Mode()&os.ModeSymlink == 0 {
			t.Fatal("the staged part is a copy, not a link to the vault file")
		}
	}
	if got, _ := os.ReadFile(staged); !bytes.Equal(got, partBody) {
		t.Fatalf("staged content differs (%d bytes, want %d)", len(got), len(partBody))
	}
	if src := call.Sources(); len(src) != 1 || src[0] != part.ID {
		t.Fatalf("sources = %v", src)
	}
	call.Cleanup()
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("the link outlived the call: %v", err)
	}
	if _, err := os.Stat(vaultFile); err != nil {
		t.Fatalf("cleanup removed the vault file: %v", err)
	}

	_, err = stager.Stage(scope, domain.StageRequest{Inputs: []string{part.ID, held.ID}})
	if err == nil || !strings.Contains(err.Error(), held.ID) || !strings.Contains(err.Error(), "platform-only") {
		t.Fatalf("a platform-only part must be refused by name, got %v", err)
	}
	if ents, _ := os.ReadDir(filepath.Join(base, "staged")); len(ents) != 0 {
		t.Fatalf("a refused staging left folders: %v", ents)
	}
}
