package domain

// Acceptance tests of ADR-0165 (operations brain datasets and model lifecycle,
// revision 2, accepted rev 2302) that belong to the domain package — written
// before the feature code (M4-T1, ENG-2374; working procedure: tests written and
// agreed before code). Each test's name carries its acceptance-test ID.
//
// Where the rest is: read-only link staging and the platform-only staging refusal
// in internal/stagedinputs/acceptance_adr0165_test.go; the datasets config block in
// internal/config/acceptance_adr0165_test.go; the premium halves in
// cambrian-premium datasets/ and models/; the Python and harness tests in
// cambrian-benchmarks tests/test_opsbrain_datasets_acceptance.py.
//
// I2 (core half) is implemented by M4-T2 (ENG-2376) and runs unconditionally.

import "testing"

// I2 (core half) A snapshot is stored as Parquet parts, each a run-ledger entry of
// kind dataset_part, with a dataset_manifest entry listing them; a model version is
// a model_version entry (D2, D6, D11). The kinds are simple additions to the run
// ledger: ValidLedgerKind admits them, so the recorder classifies, stamps provenance,
// fences and erases them like every other entry (ADR-0157 D5.2: one registry).
func TestA5_I2_DatasetAndModelLedgerKinds(t *testing.T) {
	for _, k := range []LedgerKind{"dataset_part", "dataset_manifest", "model_version"} {
		if !ValidLedgerKind(k) {
			t.Errorf("ADR-0165 D2/D6: ValidLedgerKind(%q) = false; want a ledger kind", k)
		}
	}
	// Existing kinds stay valid (the addition breaks none of them).
	for _, k := range []LedgerKind{LedgerToolResult, LedgerStepOutput, LedgerComputed, LedgerArtifact, LedgerScratch} {
		if !ValidLedgerKind(k) {
			t.Errorf("existing kind %q no longer valid", k)
		}
	}
}
