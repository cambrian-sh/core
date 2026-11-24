package stagedinputs_test

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

// platformRows is a model artifact, a held-back part, a second held-back part
// the caller may not read, and an open part.
func platformRows() map[string]domain.LedgerEntry {
	return map[string]domain.LedgerEntry{
		"led_model": {ID: "led_model", Kind: domain.LedgerArtifact, Tags: []string{"ops"},
			Args: json.RawMessage(`{"name":"pipeline.joblib"}`), Body: []byte("JOBLIB")},
		"led_held": {ID: "led_held", Kind: domain.LedgerDatasetPart, Tags: []string{"ops", domain.LedgerTagPlatformOnly},
			Body: []byte("PAR1-held"), SizeBytes: 9},
		"led_held_secret": {ID: "led_held_secret", Kind: domain.LedgerDatasetPart, Tags: []string{"secret", domain.LedgerTagPlatformOnly},
			Body: []byte("PAR1-secret"), SizeBytes: 11},
		"led_open": {ID: "led_open", Kind: domain.LedgerDatasetPart, Tags: []string{"ops"}, Body: []byte("PAR1-open"), SizeBytes: 9},
	}
}

func stagedNames(t *testing.T, call domain.StagedCall) []string {
	t.Helper()
	ents, err := os.ReadDir(stagedinputs.InputsDir(call))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

// ENG-2708 (ADR-0165 D5, I3): the platform stager stages the held-back ids it
// is handed — platform-only entries — beside the model artifact, under the
// caller's read predicate; the general stager refuses the same entry.
func TestPlatformStager_StagesHeldBackOnlyThroughItsOwnList(t *testing.T) {
	led := &memLedger{rows: platformRows()}
	reader := authz.NewEnforcingLedger(led, nil)
	ctx := domain.WithScope(context.Background(), &domain.TagPredicate{ForbiddenTags: []string{"secret"}})
	ps, err := stagedinputs.NewPlatform(stagedinputs.Config{Root: t.TempDir(), MaxFiles: 8}, reader)
	if err != nil {
		t.Fatal(err)
	}
	call, err := ps.StagePlatformSnapshot(ctx, []domain.SandboxedRunFile{{Name: "parameters.json", Data: []byte("{}")}},
		[]string{"led_model"}, []string{"led_held"})
	if err != nil {
		t.Fatalf("platform staging refused: %v", err)
	}
	if got := strings.Join(stagedNames(t, call), ","); got != "led_held.parquet,parameters.json,pipeline.joblib" {
		t.Fatalf("staged %s", got)
	}
	call.Cleanup()

	// The general stager still refuses the held-back entry, by either entry.
	general := stagedinputs.New(stagedinputs.Config{Root: t.TempDir(), MaxFiles: 8}, reader)
	if _, err := general.StageSnapshot(ctx, nil, []string{"led_model", "led_held"}); err == nil || !strings.Contains(err.Error(), "platform-only") {
		t.Fatalf("general StageSnapshot staged a platform-only entry: %v", err)
	}

	for name, c := range map[string]struct {
		ledgerIDs, heldBack []string
		want                string
	}{
		// Held-back data never passes as an ordinary input, even here (X2).
		"platform-only entry as an ordinary input": {ledgerIDs: []string{"led_held"}, heldBack: []string{"led_open"}, want: "platform-only"},
		// The held-back list does not widen the caller's scope.
		"held-back entry the caller cannot read": {ledgerIDs: []string{"led_model"}, heldBack: []string{"led_held_secret"}, want: "no such ledger entry"},
		// One id in both lists is refused, not admitted through either.
		"same id in both lists": {ledgerIDs: []string{"led_held"}, heldBack: []string{"led_held"}, want: "both"},
		"not a ledger id":       {ledgerIDs: []string{"led_model"}, heldBack: []string{"/etc/passwd"}, want: "not a run-ledger id"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			ps, err := stagedinputs.NewPlatform(stagedinputs.Config{Root: root, MaxFiles: 8}, reader)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ps.StagePlatformSnapshot(ctx, nil, c.ledgerIDs, c.heldBack); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want an error containing %q", err, c.want)
			}
			if left := runDirs(t, root); len(left) != 0 {
				t.Fatalf("a folder was left behind: %v", left)
			}
		})
	}
}

// The platform stager cannot exist without the enforced reader (AGENTS.md
// §2.3): it stages nothing but ledger entries.
func TestPlatformStager_RefusesWithoutLedger(t *testing.T) {
	if _, err := stagedinputs.NewPlatform(stagedinputs.Config{Root: t.TempDir()}, nil); err == nil {
		t.Fatal("a platform stager without a ledger reader was built")
	}
}
