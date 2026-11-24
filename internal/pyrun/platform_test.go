package pyrun

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

// mapLedger is a raw ledger; tests read it through authz.EnforcingLedger, as
// the kernel does.
type mapLedger map[string]domain.LedgerEntry

func (m mapLedger) Get(_ context.Context, id string) (*domain.LedgerEntry, error) {
	e, ok := m[id]
	if !ok {
		return nil, nil
	}
	return &e, nil
}

func (m mapLedger) Find(context.Context, domain.LedgerQuery) ([]domain.LedgerEntry, error) {
	return nil, nil
}

func heldBackLedger() domain.LedgerReader {
	return authz.NewEnforcingLedger(mapLedger{
		"led_model": {ID: "led_model", Kind: domain.LedgerArtifact, Tags: []string{"ops"},
			Args: json.RawMessage(`{"name":"pipeline.joblib"}`), Body: []byte("JOBLIB")},
		"led_held": {ID: "led_held", Kind: domain.LedgerDatasetPart, Tags: []string{"ops", domain.LedgerTagPlatformOnly},
			Body: []byte("PAR1-held"), SizeBytes: 9},
		// An open part (training rows) and a second held-back part
		// (ENG-2859: training parts are ordinary inputs).
		"led_open": {ID: "led_open", Kind: domain.LedgerDatasetPart, Tags: []string{"ops"},
			Body: []byte("PAR1-open"), SizeBytes: 9},
		"led_held2": {ID: "led_held2", Kind: domain.LedgerDatasetPart, Tags: []string{"ops", domain.LedgerTagPlatformOnly},
			Body: []byte("PAR1-hel2"), SizeBytes: 9},
	}, nil)
}

// stagedDirsUnder lists what is left in a stager root.
func stagedDirsUnder(t *testing.T, root string) []string {
	t.Helper()
	ents, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

// The platform kind never runs through the general port (ENG-2708): Run and
// RunBatch refuse it before anything is queued.
func TestValidate_RefusesPlatformKindOnTheGeneralRun(t *testing.T) {
	err := validate(domain.SandboxedRunRequest{Kind: domain.SandboxedRunPlatform, Module: "m"})
	if err == nil || !strings.Contains(err.Error(), "PlatformScoringRun") {
		t.Fatalf("validate admitted the platform kind: %v", err)
	}
	r, err := New(baseOptions())
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.Run(context.Background(), domain.SandboxedRunRequest{Kind: domain.SandboxedRunPlatform, Module: "m",
		LedgerInputs: []string{"led_held"}})
	if res.Status != domain.SandboxedRunRefused || !errors.Is(err, domain.ErrSandboxedRunRefused) || res.Cause != domain.SandboxedCauseInvalid {
		t.Fatalf("Run: status %s cause %q err %v", res.Status, res.Cause, err)
	}
	b, err := r.RunBatch(context.Background(), domain.SandboxedBatchRequest{Kind: domain.SandboxedRunPlatform, Worker: "w", Module: "m",
		ArtifactSet: domain.SandboxedArtifactSet{Version: "v", LedgerInputs: []string{"led_held"}}, Rows: json.RawMessage(`[]`)})
	if b.Status != domain.SandboxedRunRefused || !errors.Is(err, domain.ErrSandboxedRunRefused) {
		t.Fatalf("RunBatch: status %s err %v", b.Status, err)
	}
}

// NewPlatform refuses a missing runner or stager (AGENTS.md §2.3), and a
// malformed platform request is refused before it is queued.
func TestPlatform_ConstructionAndValidation(t *testing.T) {
	r, err := New(baseOptions())
	if err != nil {
		t.Fatal(err)
	}
	ps, err := stagedinputs.NewPlatform(stagedinputs.Config{Root: t.TempDir()}, heldBackLedger())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewPlatform(nil, ps); err == nil {
		t.Fatal("a platform run without a runner was built")
	}
	if _, err := NewPlatform(r, nil); err == nil {
		t.Fatal("a platform run without a stager was built")
	}
	p, err := NewPlatform(r, ps)
	if err != nil {
		t.Fatal(err)
	}
	ok := domain.PlatformScoringRequest{Module: "cambrian_methods.modelling.heldback", ModelArtifacts: []string{"led_model"}, HeldBack: []string{"led_held"}}
	for name, mut := range map[string]func(*domain.PlatformScoringRequest){
		"no module":           func(q *domain.PlatformScoringRequest) { q.Module = "" },
		"not a module name":   func(q *domain.PlatformScoringRequest) { q.Module = "../x" },
		"no model":            func(q *domain.PlatformScoringRequest) { q.ModelArtifacts = nil },
		"no held-back parts":  func(q *domain.PlatformScoringRequest) { q.HeldBack = nil },
		"model is held back":  func(q *domain.PlatformScoringRequest) { q.ModelArtifacts = []string{"led_held"} },
		"held back not an id": func(q *domain.PlatformScoringRequest) { q.HeldBack = []string{"/data/x.parquet"} },
		"model not an id":     func(q *domain.PlatformScoringRequest) { q.ModelArtifacts = []string{"model.pkl"} },
		"training not an id":  func(q *domain.PlatformScoringRequest) { q.TrainingParts = []string{"open.parquet"} },
		"training is held":    func(q *domain.PlatformScoringRequest) { q.TrainingParts = []string{"led_held"} },
		"training is model":   func(q *domain.PlatformScoringRequest) { q.TrainingParts = []string{"led_model"} },
		"bad parameters":      func(q *domain.PlatformScoringRequest) { q.Parameters = json.RawMessage(`{`) },
		"bad output type": func(q *domain.PlatformScoringRequest) {
			q.Outputs = []domain.SandboxedOutputField{{Name: "v", Type: "blob"}}
		},
		"negative limit": func(q *domain.PlatformScoringRequest) { q.Limits.MemoryMB = -1 },
		"parameters file name": func(q *domain.PlatformScoringRequest) {
			q.Outputs = []domain.SandboxedOutputField{{Name: "", Type: "number"}}
		},
	} {
		q := ok
		mut(&q)
		res, err := p.Score(context.Background(), q)
		if res.Status != domain.SandboxedRunRefused || res.Cause != domain.SandboxedCauseInvalid || !errors.Is(err, domain.ErrSandboxedRunRefused) {
			t.Errorf("%s: status %s cause %q err %v", name, res.Status, res.Cause, err)
		}
	}
	if res, err := UnavailablePlatform(errors.New("no env")).Score(context.Background(), ok); res.Status != domain.SandboxedRunRefused ||
		!errors.Is(err, domain.ErrSandboxedRunRefused) {
		t.Fatalf("unavailable platform run: %s %v", res.Status, err)
	}
}

// End to end through the real sandbox (ENG-2708, ADR-0165 D5): the platform
// scoring run stages a platform-only part beside the model artifact, at the
// first-party tier, under the caller's predicate, and the folder is gone
// afterwards. The general run on the same runner, with a stager over the same
// ledger, refuses the same part.
func TestE2E_PlatformScoringRunStagesHeldBackData(t *testing.T) {
	led := heldBackLedger()
	var general *stagedinputs.Stager
	env := newE2E(t, fakePython(t), func(o *Options) {
		general = stagedinputs.New(stagedinputs.Config{Root: filepath.Join(o.Policy.WorkRoot, "..", "staged"), MaxFiles: 8, MaxTotalBytes: 1 << 20}, led)
		o.Stager = general
	})
	root := filepath.Join(env.root, "methods", "platform-staged")
	ps, err := stagedinputs.NewPlatform(stagedinputs.Config{Root: root, MaxFiles: 8, MaxTotalBytes: 1 << 20}, led)
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewPlatform(env.runner, ps)
	if err != nil {
		t.Fatal(err)
	}
	ctx := domain.WithScope(context.Background(), &domain.TagPredicate{Bypass: true})
	res, err := p.Score(ctx, domain.PlatformScoringRequest{Label: "platform:score", Module: "fixture.inputs",
		ModelArtifacts: []string{"led_model"}, HeldBack: []string{"led_held"}, Parameters: json.RawMessage(`{"metric":"auc"}`),
		Outputs: []domain.SandboxedOutputField{{Name: "module", Type: "string"}, {Name: "files", Type: "array"},
			{Name: "parameters", Type: "object"}, {Name: "inputs_dir", Type: "string"}}})
	if !enforceable(t, res, err) {
		return
	}
	mustSucceed(t, res, err)
	assertKernelOnlyMechanism(t, res.Containment)
	var files []string
	_ = json.Unmarshal(res.Outputs["files"], &files)
	if strings.Join(files, ",") != "led_held.parquet,parameters.json,pipeline.joblib" {
		t.Fatalf("the platform run saw %v", files)
	}
	if string(res.Outputs["parameters"]) != `{"metric":"auc"}` {
		t.Fatalf("parameters %s", res.Outputs["parameters"])
	}
	if left := stagedDirsUnder(t, root); len(left) != 0 {
		t.Fatalf("the platform run left staged folders: %v", left)
	}

	// Training parts (ENG-2859) are staged beside them, named by id; a
	// platform-only entry passed as a training part is refused.
	outs := []domain.SandboxedOutputField{{Name: "module", Type: "string"}, {Name: "files", Type: "array"},
		{Name: "parameters", Type: "object"}, {Name: "inputs_dir", Type: "string"}}
	tres, terr := p.Score(ctx, domain.PlatformScoringRequest{Module: "fixture.inputs", ModelArtifacts: []string{"led_model"},
		HeldBack: []string{"led_held"}, TrainingParts: []string{"led_open"}, Outputs: outs})
	mustSucceed(t, tres, terr)
	files = nil
	_ = json.Unmarshal(tres.Outputs["files"], &files)
	if strings.Join(files, ",") != "led_held.parquet,led_open.parquet,parameters.json,pipeline.joblib" {
		t.Fatalf("with training parts the platform run saw %v", files)
	}
	xres, xerr := p.Score(ctx, domain.PlatformScoringRequest{Module: "fixture.inputs", ModelArtifacts: []string{"led_model"},
		HeldBack: []string{"led_held"}, TrainingParts: []string{"led_held2"}, Outputs: outs})
	if xres.Status != domain.SandboxedRunRefused || !errors.Is(xerr, domain.ErrSandboxedRunRefused) || !strings.Contains(xerr.Error(), "platform-only") {
		t.Fatalf("a platform-only training part was staged: status %s err %v", xres.Status, xerr)
	}

	// The general run refuses the held-back part: an agent-parameterisable run
	// never stages platform-only data, on the very same runner.
	gres, gerr := env.runner.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Label: "method:x@1",
		Module: "fixture.inputs", LedgerInputs: []string{"led_held"},
		Outputs: []domain.SandboxedOutputField{{Name: "module", Type: "string"}, {Name: "files", Type: "array"},
			{Name: "parameters", Type: "object"}, {Name: "inputs_dir", Type: "string"}}})
	if gres.Status != domain.SandboxedRunRefused || !strings.HasPrefix(gres.Cause, domain.SandboxedCauseInputs) ||
		!errors.Is(gerr, domain.ErrSandboxedRunRefused) || !strings.Contains(gerr.Error(), "platform-only") {
		t.Fatalf("the general run staged held-back data: status %s cause %q err %v", gres.Status, gres.Cause, gerr)
	}
	// A scope that forbids the part refuses the platform run too: the
	// platform list does not widen what the caller may read.
	fctx := domain.WithScope(context.Background(), &domain.TagPredicate{ForbiddenTags: []string{"ops"}})
	fres, ferr := p.Score(fctx, domain.PlatformScoringRequest{Module: "fixture.inputs", ModelArtifacts: []string{"led_model"},
		HeldBack: []string{"led_held"}, Outputs: []domain.SandboxedOutputField{{Name: "module", Type: "string"}}})
	if fres.Status != domain.SandboxedRunRefused || !errors.Is(ferr, domain.ErrSandboxedRunRefused) {
		t.Fatalf("a forbidden scope still staged: status %s err %v", fres.Status, ferr)
	}
}
