package pyrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cambrian-sh/core/domain"
)

// The long-running mode and artifact outputs (ADR-0164 D4 revision 3,
// ENG-2379) through the real sandbox, with testdata/fakepython standing in for
// CPython (its worker mode follows the protocol in worker.go).

// recLedger is a run-ledger writer that keeps what it was asked to record.
type recLedger struct {
	mu   sync.Mutex
	recs []domain.LedgerRecord
	fail error
}

func (l *recLedger) Record(_ context.Context, rec domain.LedgerRecord) (domain.LedgerEntry, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fail != nil {
		return domain.LedgerEntry{}, l.fail
	}
	l.recs = append(l.recs, rec)
	return domain.LedgerEntry{ID: fmt.Sprintf("led_art%d", len(l.recs)), Kind: rec.Kind}, nil
}

func (l *recLedger) records() []domain.LedgerRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]domain.LedgerRecord(nil), l.recs...)
}

var scoreOutputs = []domain.SandboxedOutputField{
	{Name: "n", Type: "integer"}, {Name: "sum", Type: "number"}, {Name: "model", Type: "string"},
	{Name: "process", Type: "integer", Optional: true},
}

func rowsJSON(vals ...float64) json.RawMessage {
	rs := make([]map[string]float64, len(vals))
	for i, v := range vals {
		rs[i] = map[string]float64{"v": v}
	}
	b, _ := json.Marshal(rs)
	return b
}

func batchReq(worker, version, scriptText string, rows json.RawMessage) domain.SandboxedBatchRequest {
	return domain.SandboxedBatchRequest{Kind: domain.SandboxedRunMethod, Label: "test:worker", Worker: worker,
		ArtifactSet: domain.SandboxedArtifactSet{Version: version,
			Files: []domain.SandboxedRunFile{{Name: "model.txt", Data: []byte("model-" + version)}}},
		Script: scriptText, Rows: rows, Outputs: scoreOutputs}
}

// processOf is the identity of the worker process that served the batch. A
// restart is seen by a new identity, not a new PID: under bubblewrap every
// worker is PID 2 of its own PID namespace (CAMBR-DF187).
func processOf(t *testing.T, res domain.SandboxedBatchResult) int64 {
	t.Helper()
	var id int64
	if err := json.Unmarshal(res.Outputs["process"], &id); err != nil {
		t.Fatalf("process: %v (%v)", err, res.Outputs)
	}
	return id
}

func batchEnforceable(t *testing.T, res domain.SandboxedBatchResult, err error) bool {
	t.Helper()
	return enforceable(t, domain.SandboxedRunResult{Status: res.Status, Cause: res.Cause, Containment: res.Containment}, err)
}

// I7: one process serves many batches; each batch's outputs equal a one-shot
// run on the same rows; the worker is offline; a new artifact set restarts it;
// it holds a concurrency slot while up.
func TestE2E_WorkerServesBatchesLikeOneShotRuns(t *testing.T) {
	env := newE2E(t, fakePython(t), func(o *Options) { o.MaxConcurrent = 1 })
	defer env.runner.Close()
	addr, stop := listen(t)
	defer stop()
	ctx := context.Background()
	scriptText := script("connect "+addr, "process")
	outs := append(append([]domain.SandboxedOutputField(nil), scoreOutputs...),
		domain.SandboxedOutputField{Name: "connected:" + addr, Type: "boolean"})
	firstProc := int64(0)
	for i := 1; i <= 5; i++ {
		rows := rowsJSON(float64(i), float64(2*i))
		req := batchReq("model:m1", "v1", scriptText, rows)
		req.Outputs = outs
		res, err := env.runner.RunBatch(ctx, req)
		if !batchEnforceable(t, res, err) {
			return
		}
		if err != nil || res.Status != domain.SandboxedRunSucceeded {
			t.Fatalf("batch %d: %s %q %v\n%s", i, res.Status, res.Cause, err, res.Stderr)
		}
		if res.Restarted != (i == 1) {
			t.Errorf("batch %d restarted=%v", i, res.Restarted)
		}
		if p := processOf(t, res); firstProc == 0 {
			firstProc = p
		} else if p != firstProc {
			t.Errorf("batch %d ran in another process (%d, first %d)", i, p, firstProc)
		}
		if string(res.Outputs["connected:"+addr]) != "false" {
			t.Errorf("the worker reached %s: it must be offline", addr)
		}
	}
	if env.runner.running.Load() != 1 {
		t.Fatalf("an idle worker must hold its slot: running=%d", env.runner.running.Load())
	}
	// A different artifact set restarts the worker.
	res, err := env.runner.RunBatch(ctx, batchReq("model:m1", "v2", script("process"), rowsJSON(1)))
	if err != nil || !res.Restarted || processOf(t, res) == firstProc || string(res.Outputs["model"]) != `"model-v2"` {
		t.Fatalf("artifact change: %+v %v", res, err)
	}
	if env.runner.running.Load() != 1 {
		t.Fatalf("the replaced worker must give its slot back: running=%d", env.runner.running.Load())
	}
}

// I7 (equality): batch outputs equal a one-shot run's on the same rows.
func TestE2E_WorkerBatchEqualsOneShot(t *testing.T) {
	env := newE2E(t, fakePython(t), func(o *Options) { o.MaxConcurrent = 2 })
	defer env.runner.Close()
	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		rows := rowsJSON(float64(i), 0.5, 10)
		b, err := env.runner.RunBatch(ctx, batchReq("model:eq", "v1", script("noop"), rows))
		if !batchEnforceable(t, b, err) {
			return
		}
		one, err2 := env.runner.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod,
			Script:  script("score rows.json"),
			Files:   []domain.SandboxedRunFile{{Name: "rows.json", Data: rows}, {Name: "model.txt", Data: []byte("model-v1")}},
			Outputs: scoreOutputs[:3]})
		if err != nil || err2 != nil {
			t.Fatalf("batch %v / one-shot %v", err, err2)
		}
		for _, k := range []string{"n", "sum", "model"} {
			if string(b.Outputs[k]) != string(one.Outputs[k]) {
				t.Errorf("batch %d %s: worker %s, one-shot %s", i, k, b.Outputs[k], one.Outputs[k])
			}
		}
	}
}

// X3 + I7 restarts: a crash mid-batch, a per-batch wall-clock breach, a memory
// breach and an error in score each return no outputs for that batch, and the
// next batch is served by a restarted process.
func TestE2E_WorkerFailuresRestart(t *testing.T) {
	// Each subtest's worker keeps its slot while idle: one slot per subtest.
	env := newE2E(t, fakePython(t), func(o *Options) { o.MaxConcurrent = 8 })
	defer env.runner.Close()
	ctx := context.Background()
	for _, c := range []struct {
		name, directive, cause string
		limits                 domain.SandboxedRunLimits
	}{
		{"crash", "crash_on 2", "exit 3", domain.SandboxedRunLimits{}},
		{"wall", "sleep_on 2 30", domain.SandboxedCauseWallClock, domain.SandboxedRunLimits{WallClock: time.Second}},
		{"memory", "hog_on 2", domain.SandboxedCauseMemory, domain.SandboxedRunLimits{MemoryMB: 128}},
		{"error", "error_on 2", domain.SandboxedCauseBatchError, domain.SandboxedRunLimits{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			key := "model:" + c.name
			mk := func() domain.SandboxedBatchRequest {
				r := batchReq(key, "v1", script(c.directive, "process"), rowsJSON(1, 2))
				r.Limits = c.limits
				return r
			}
			first, err := env.runner.RunBatch(ctx, mk())
			if !batchEnforceable(t, first, err) {
				return
			}
			if err != nil {
				t.Fatalf("batch 1: %+v %v", first, err)
			}
			bad, err := env.runner.RunBatch(ctx, mk())
			if bad.Status != domain.SandboxedRunFailed || !strings.HasPrefix(bad.Cause, c.cause) ||
				!errors.Is(err, domain.ErrSandboxedRunFailed) || len(bad.Outputs) != 0 {
				t.Fatalf("batch 2: status=%s cause=%q outputs=%v err=%v\n%s", bad.Status, bad.Cause, bad.Outputs, err, bad.Stderr)
			}
			next, err := env.runner.RunBatch(ctx, mk())
			if err != nil || !next.Restarted || processOf(t, next) == processOf(t, first) {
				t.Fatalf("batch 3 must run on a restarted worker: %+v %v", next, err)
			}
		})
	}
}

// X3: a request queued for an artifact set that is replaced meanwhile is
// refused (artifact set changed); the new set's requests are served.
func TestE2E_WorkerArtifactSetChangeRefusesQueued(t *testing.T) {
	env := newE2E(t, fakePython(t), func(o *Options) { o.MaxConcurrent = 2 })
	defer env.runner.Close()
	ctx := context.Background()
	// Warm v1, then hold it busy with a slow batch.
	if res, err := env.runner.RunBatch(ctx, batchReq("model:x", "v1", script("sleep_on 2 2"), rowsJSON(1))); !batchEnforceable(t, res, err) {
		return
	} else if err != nil {
		t.Fatalf("warm: %v", err)
	}
	var wg sync.WaitGroup
	var slow, queued domain.SandboxedBatchResult
	var queuedErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		slow, _ = env.runner.RunBatch(ctx, batchReq("model:x", "v1", script("sleep_on 2 2"), rowsJSON(1)))
	}()
	time.Sleep(300 * time.Millisecond)
	go func() {
		defer wg.Done()
		queued, queuedErr = env.runner.RunBatch(ctx, batchReq("model:x", "v1", script("sleep_on 2 2"), rowsJSON(1)))
	}()
	time.Sleep(300 * time.Millisecond)
	v2, err := env.runner.RunBatch(ctx, batchReq("model:x", "v2", script("noop"), rowsJSON(5)))
	wg.Wait()
	if err != nil || string(v2.Outputs["model"]) != `"model-v2"` || !v2.Restarted {
		t.Fatalf("v2: %+v %v", v2, err)
	}
	if slow.Status != domain.SandboxedRunSucceeded {
		t.Errorf("the batch in flight when the set changed completes: %+v", slow)
	}
	if queued.Status != domain.SandboxedRunRefused || queued.Cause != domain.SandboxedCauseArtifactSetChanged ||
		!errors.Is(queuedErr, domain.ErrSandboxedRunRefused) {
		t.Errorf("queued v1 request: status=%s cause=%q err=%v", queued.Status, queued.Cause, queuedErr)
	}
	env.runner.Close()
	assertNoRunFolders(t, env)
}

// The idle timer gives the slot back and Close stops every worker.
func TestE2E_WorkerIdleAndClose(t *testing.T) {
	env := newE2E(t, fakePython(t), func(o *Options) { o.WorkerIdle = 500 * time.Millisecond })
	ctx := context.Background()
	res, err := env.runner.RunBatch(ctx, batchReq("model:idle", "v1", script("noop"), rowsJSON(1)))
	if !batchEnforceable(t, res, err) {
		return
	}
	if err != nil || env.runner.running.Load() != 1 {
		t.Fatalf("%v running=%d", err, env.runner.running.Load())
	}
	deadline := time.Now().Add(10 * time.Second)
	for env.runner.running.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if env.runner.running.Load() != 0 {
		t.Fatal("an idle worker kept its slot")
	}
	if _, err := env.runner.RunBatch(ctx, batchReq("model:idle", "v1", script("noop"), rowsJSON(1))); err != nil {
		t.Fatalf("after idle stop: %v", err)
	}
	_ = env.runner.Close()
	if env.runner.running.Load() != 0 {
		t.Fatal("Close left a worker running")
	}
	if res, err := env.runner.RunBatch(ctx, batchReq("model:idle", "v1", script("noop"), rowsJSON(1))); res.Status != domain.SandboxedRunRefused || err == nil {
		t.Fatalf("a closed runner must refuse: %+v", res)
	}
	assertNoRunFolders(t, env)
}

// I8: declared artifacts become run-ledger entries derived from the run's
// inputs with the computation record as provenance; an undeclared file, an
// oversize artifact or a missing required one fails the run; artifacts need a
// provenance and a ledger.
func TestE2E_ArtifactOutputs(t *testing.T) {
	led := &recLedger{}
	env := newE2E(t, fakePython(t), func(o *Options) { o.Ledger = led; o.MaxArtifactBytes = 4096 })
	ctx := context.Background()
	req := domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Label: "method:fit@1",
		Script:     script("artifact model.pkl 100", "artifact parts/p0.parquet 200"),
		Artifacts:  []domain.SandboxedArtifactDecl{{Name: "model.pkl"}, {Name: "parts/p0.parquet"}},
		Provenance: "cmp_abc", InputClassifications: [][]string{{"finance"}},
		Outputs: nil}
	res, err := env.runner.Run(ctx, req)
	if !enforceable(t, res, err) {
		return
	}
	mustSucceed(t, res, err)
	if len(res.Artifacts) != 2 || res.Artifacts[0].Name != "model.pkl" || res.Artifacts[0].SizeBytes != 100 ||
		res.Artifacts[1].Name != "parts/p0.parquet" || !strings.HasPrefix(res.Artifacts[0].LedgerID, "led_") {
		t.Fatalf("artifacts %+v", res.Artifacts)
	}
	recs := led.records()
	if len(recs) != 2 {
		t.Fatalf("%d ledger records", len(recs))
	}
	r0 := recs[0]
	if r0.Kind != domain.LedgerArtifact || len(r0.Body) != 100 || r0.ToolName != ArtifactToolName ||
		!strings.Contains(string(r0.ArgsJSON), `"computation":"cmp_abc"`) ||
		len(r0.SourceClassifications) != 1 || r0.SourceClassifications[0][0] != "finance" ||
		recs[1].ContentType != "application/vnd.apache.parquet" {
		t.Fatalf("record %+v / %s", r0, recs[1].ContentType)
	}
	if _, ok := res.Outputs["model.pkl"]; ok {
		t.Fatal("an artifact must never be inlined as JSON")
	}

	for name, c := range map[string]struct {
		req   domain.SandboxedRunRequest
		cause string
	}{
		"undeclared": {domain.SandboxedRunRequest{Script: script("artifact extra.bin 10")}, "artifacts: undeclared artifact extra.bin"},
		"oversize": {domain.SandboxedRunRequest{Script: script("artifact big.bin 5000"), Provenance: "cmp_x",
			Artifacts: []domain.SandboxedArtifactDecl{{Name: "big.bin"}}}, "artifacts: big.bin is 5000 bytes"},
		"missing": {domain.SandboxedRunRequest{Script: script("set ok=true"), Provenance: "cmp_x",
			Artifacts: []domain.SandboxedArtifactDecl{{Name: "model.pkl"}},
			Outputs:   []domain.SandboxedOutputField{{Name: "ok", Type: "boolean"}}}, "artifacts: the run did not write"},
	} {
		c.req.Kind = domain.SandboxedRunMethod
		res, err := env.runner.Run(ctx, c.req)
		if res.Status != domain.SandboxedRunFailed || !strings.HasPrefix(res.Cause, c.cause) || !errors.Is(err, domain.ErrSandboxedRunFailed) {
			t.Errorf("%s: status=%s cause=%q err=%v", name, res.Status, res.Cause, err)
		}
	}
	if len(led.records()) != 2 {
		t.Errorf("a failed run recorded artifacts: %d records", len(led.records()))
	}
	// No provenance: refused before launch.
	res, err = env.runner.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Script: script("set ok=true"),
		Artifacts: []domain.SandboxedArtifactDecl{{Name: "m.pkl"}}})
	if res.Status != domain.SandboxedRunRefused || !errors.Is(err, domain.ErrSandboxedRunRefused) {
		t.Errorf("artifacts without provenance: %+v", res)
	}
	// No ledger: failed naming it.
	env2 := newE2E(t, fakePython(t), nil)
	res, err = env2.runner.Run(ctx, domain.SandboxedRunRequest{Kind: domain.SandboxedRunMethod, Script: script("artifact m.pkl 10"),
		Provenance: "cmp_x", Artifacts: []domain.SandboxedArtifactDecl{{Name: "m.pkl"}}})
	if res.Status != domain.SandboxedRunFailed || !strings.Contains(res.Cause, "run ledger is unavailable") || err == nil {
		t.Errorf("no ledger: %+v", res)
	}
	assertNoRunFolders(t, env)
}
