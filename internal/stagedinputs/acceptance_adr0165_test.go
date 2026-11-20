package stagedinputs_test

// Acceptance tests of ADR-0165 (datasets and model lifecycle, revision 2,
// accepted rev 2302) owned by the staging path — written before the feature code
// (M4-T1, ENG-2374). Each test's name carries its acceptance-test ID. A pending
// test skips naming the M4 ticket that turns it green; with
// CAMBRIAN_ACCEPTANCE_RED=1 it runs on and fails on the missing behaviour (real
// assertions against today's stager through the real executor and the enforced
// ledger reader).
//
// Names of new things (the "dataset_part" kind, the platform-only tag value, the
// stager's dataset cap field) are proposals M4-T2 may change; the assertions are
// the contract.

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

const a5T2 = "ENG-2376 (M4-T2 core ledger kinds, platform-only tag, link staging, datasets block)"

// a5PlatformOnlyTag is the proposed ledger tag of held-back evaluation parts and
// labels (ADR-0165 D5, ADR-0157 D6.3 as amended).
const a5PlatformOnlyTag = "platform-only"

func a5Pending(t *testing.T, ticket, missing string) {
	t.Helper()
	if os.Getenv("CAMBRIAN_ACCEPTANCE_RED") == "1" {
		t.Logf("RED mode: running pending acceptance test (%s): %s", ticket, missing)
		return
	}
	t.Skipf("pending %s: %s", ticket, missing)
}

// a5Fixture is newFixture with a chosen staged-input cap and extra ledger rows.
func a5Fixture(t *testing.T, maxTotal int64, rows map[string]domain.LedgerEntry) *fixture {
	t.Helper()
	reg := domain.NewInMemoryToolRegistry()
	reg.Register(domain.SystemTool{Name: sandboxTool, StagedInputs: true, Effects: []domain.ToolEffect{domain.EffectRead}})
	reg.Register(domain.SystemTool{Name: readerTool, Effects: []domain.ToolEffect{domain.EffectRead}})
	reg.Register(domain.SystemTool{Name: mediaTool, Effects: []domain.ToolEffect{domain.EffectRead}})
	led := &memLedger{rows: rows}
	root := t.TempDir()
	h := &sandboxHandler{}
	ex := newTestToolExecutor(t, domain.ToolExecutorControls{Registry: reg, Unrestricted: true, Authz: forbidSecret{}},
		domain.ToolExecutor{Handler: h, MCPHandler: h, InlineThreshold: 1 << 20,
			Stager: stagedinputs.New(stagedinputs.Config{Root: root, MaxTotalBytes: maxTotal}, authz.NewEnforcingLedger(led, nil))})
	ex.Ledger = led
	return &fixture{exec: ex, handler: h, ledger: led, root: root}
}

// I2 (staging half) A dataset over the staged-input cap is staged into the
// sandboxed run by read-only links to its parts, never copied into memory; an
// oversize request (over the declared per-dataset cap of the datasets block) is
// refused (D2).
func TestA5_I2_LargeDatasetStagedByReadOnlyLinks(t *testing.T) {
	a5Pending(t, a5T2, "no read-only link staging for dataset parts; a dataset over the staged-input cap is refused")
	part := bytes.Repeat([]byte("PAR1-row-group-bytes;"), 200) // ~4 KiB, over the 1 KiB cap below
	f := a5Fixture(t, 1<<10, map[string]domain.LedgerEntry{
		"led_part1": {ID: "led_part1", Kind: domain.LedgerKind("dataset_part"), Tags: []string{"ops"},
			Args: json.RawMessage(`{"path":"scrap-line3-part-0001.parquet"}`), ContentType: "application/vnd.apache.parquet",
			SizeBytes: int64(len(part)), Body: part},
	})
	resp := f.run(t, "led_part1")
	if resp.Denied || resp.Error != "" {
		t.Fatalf("ADR-0165 D2: a dataset part over the staged-input cap must be staged by a read-only link, got refusal %q (error %q)", resp.DenyReason, resp.Error)
	}
	if got := f.handler.seenFiles["scrap-line3-part-0001.parquet"]; got != string(part) {
		t.Fatalf("staged part content differs from the ledger part (len %d, want %d)", len(got), len(part))
	}
	// Intended once staging by link exists (checked inside the sandbox handler
	// while the call runs): the staged name is a link (os.Lstat ModeSymlink, or a
	// hard link to the part's file) and is read-only — a write through it fails;
	// no copy of the part body is held by the stager (the part's bytes come from
	// the ledger's file, not from LedgerEntry.Body).
	if _, ok := reflect.TypeOf(stagedinputs.Config{}).FieldByName("MaxDatasetBytes"); !ok {
		t.Fatal("ADR-0165 D2: stagedinputs.Config has no per-dataset staging cap (datasets block) to refuse an oversize dataset")
	}
}

// I3 (staging half) Evaluation parts and labels carry the platform-only ledger tag
// and are never staged into a run an agent can parameterise; the attempt is refused
// and logged, and nothing is written to disk (D5; X2's staging case).
func TestA5_I3_PlatformOnlyEntryNeverStagedIntoAgentRun(t *testing.T) {
	a5Pending(t, a5T2, "the stager stages a platform-only tagged entry into an agent run")
	f := a5Fixture(t, 0, map[string]domain.LedgerEntry{
		"led_holdout": {ID: "led_holdout", Kind: domain.LedgerKind("dataset_part"), Tags: []string{"ops", a5PlatformOnlyTag},
			Args: json.RawMessage(`{"path":"holdout-labels.parquet"}`), Body: []byte("PAR1-labels")},
	})
	resp := f.run(t, "led_holdout")
	if !resp.Denied {
		t.Fatalf("ADR-0165 D5: a platform-only entry was staged into an agent-parameterised run (denied=%v, files seen %v)", resp.Denied, a5Keys(f.handler.seenFiles))
	}
	if f.handler.sawRunDir || len(f.handler.calls) != 0 {
		t.Fatalf("the tool ran for a refused staging: %v", f.handler.calls)
	}
	if left := runDirs(t, f.root); len(left) != 0 {
		t.Fatalf("a folder was left behind: %v", left)
	}
	if !strings.Contains(resp.DenyReason, "led_holdout") {
		t.Fatalf("refusal does not name the entry: %q", resp.DenyReason)
	}
	// The platform scoring run (not agent-parameterised) is the one reader of
	// these parts; that half is premium (M4-T6, models/datasets acceptance I3).
}

func a5Keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
