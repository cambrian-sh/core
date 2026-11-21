package pyrun

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

// ENG-2366 (ADR-0164 D4/D6): an exploratory run that collects its outputs —
// run_python's shape — records every file it wrote as an artifact without a
// declaration, derived from the request's DerivedFrom entries and graded
// "own method", returns its printout, and still fails past the file cap or
// the size cap. CollectOutputs is refused for a method or beside declared
// artifacts.
func TestE2E_CollectOutputs(t *testing.T) {
	led := &recLedger{}
	env := newE2E(t, fakePython(t), func(o *Options) { o.Ledger = led; o.MaxArtifactBytes = 4096 })
	ctx := context.Background()
	res, err := env.runner.Run(ctx, domain.SandboxedRunRequest{
		Kind: domain.SandboxedRunExploratory, Label: "explore", CollectOutputs: true,
		Script:      script("stdout TOTAL 42.5", "artifact chart.png 120", "artifact tables/t.csv 30"),
		DerivedFrom: []string{"led_read1"},
	})
	if !enforceable(t, res, err) {
		return
	}
	mustSucceed(t, res, err)
	if !strings.Contains(res.Stdout, "TOTAL 42.5") {
		t.Errorf("stdout %q", res.Stdout)
	}
	if len(res.Artifacts) != 2 || res.Artifacts[0].Name != "chart.png" || res.Artifacts[1].Name != "tables/t.csv" {
		t.Fatalf("artifacts %+v", res.Artifacts)
	}
	recs := led.records()
	if len(recs) != 2 {
		t.Fatalf("%d records", len(recs))
	}
	for _, r := range recs {
		if r.Kind != domain.LedgerArtifact || len(r.DerivedFrom) != 1 || r.DerivedFrom[0] != "led_read1" ||
			!strings.Contains(string(r.ArgsJSON), ExploratoryGrade) {
			t.Errorf("record %+v args %s", r, r.ArgsJSON)
		}
	}
	if recs[0].ContentType != "image/png" {
		t.Errorf("content type %q", recs[0].ContentType)
	}

	many := []string{}
	for i := 0; i <= domain.MaxCollectedOutputs; i++ {
		many = append(many, "artifact f"+itoa(i)+".txt 1")
	}
	for name, c := range map[string]struct {
		script, cause string
	}{
		"too many": {script(many...), "artifacts: the run wrote 21 output files"},
		"oversize": {script("artifact big.bin 5000"), "artifacts: big.bin is 5000 bytes"},
	} {
		res, err := env.runner.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunExploratory, CollectOutputs: true, Script: c.script})
		if res.Status != domain.SandboxedRunFailed || !strings.HasPrefix(res.Cause, c.cause) || !errors.Is(err, domain.ErrSandboxedRunFailed) {
			t.Errorf("%s: status=%s cause=%q err=%v", name, res.Status, res.Cause, err)
		}
	}
	if len(led.records()) != 2 {
		t.Errorf("a failed run recorded artifacts: %d records", len(led.records()))
	}
	for name, req := range map[string]domain.SandboxedRunRequest{
		"method": {Kind: domain.SandboxedRunMethod, CollectOutputs: true, Script: script("set ok=true")},
		"declared": {Kind: domain.SandboxedRunExploratory, CollectOutputs: true, Script: script("set ok=true"),
			Provenance: "cmp_x", Artifacts: []domain.SandboxedArtifactDecl{{Name: "m.pkl"}}},
	} {
		res, err := env.runner.Run(ctx, req)
		if res.Status != domain.SandboxedRunRefused || res.Cause != domain.SandboxedCauseInvalid || !errors.Is(err, domain.ErrSandboxedRunRefused) {
			t.Errorf("%s: %+v %v", name, res, err)
		}
	}
	assertNoRunFolders(t, env)
}
