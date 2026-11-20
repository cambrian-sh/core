package app

// Acceptance tests of ADR-0164 (operations brain method runtime and library,
// revision 3, accepted rev 2305) that belong to core — written before the feature
// code (M3-T1, ENG-2349; working procedure: tests written and agreed before code).
// ADR-0164 D4/D10 put the one "sandboxed Python run" in core: the
// domain.SandboxedPythonRun port, composed here in app/ from pyenv, the tiered
// sandbox and staged inputs, exposed to premium through KernelServices, with its
// limits in a new `methods` config block. Each test's name carries its
// acceptance-test ID. The premium half is in cambrian-premium
// methods/acceptance_adr0164_test.go; numerics (F1-F3, R3) and the harness
// entries (S1, S2, B1, B2) are in cambrian-benchmarks.
//
// A pending test skips naming the M3 ticket that turns it green; with
// CAMBRIAN_ACCEPTANCE_RED=1 it runs on and fails on the missing behaviour: a real
// reflection check where the API is absent (KernelServices has no
// SandboxedPythonRun, ExecutionConfig no Methods block), otherwise an explicit
// failure naming what is missing, with the intended assertions as comments.

import (
	"os"
	"reflect"
	"testing"

	"github.com/cambrian-sh/core/internal/config"
)

const a4RedEnv = "CAMBRIAN_ACCEPTANCE_RED"

const (
	a4T2  = "ENG-2358 (M3-T2 core sandboxed Python run)"
	a4T8  = "ENG-2364 (M3-T8 computation and citation records)"
	a4T12 = "ENG-2379 (M3-T12 long-running mode and artifact outputs)"
	a4M19 = "ENG-2328 (M1-T9 fenced series and as-of reads)"
)

func a4Pending(t *testing.T, ticket, missing string) {
	t.Helper()
	if os.Getenv(a4RedEnv) == "1" {
		t.Logf("RED mode: running pending acceptance test (%s): %s", ticket, missing)
		return
	}
	t.Skipf("pending %s: %s", ticket, missing)
}

// a4RequireField fails when the struct type of v has no field name.
func a4RequireField(t *testing.T, v any, name string) {
	t.Helper()
	if _, ok := reflect.TypeOf(v).FieldByName(name); !ok {
		t.Fatalf("%T has no field %s", v, name)
	}
}

// I2 The sandboxed Python run is offline (an attempted connection fails and is
// logged), at the kernel-only tier with on_unavailable = refuse (a host that
// cannot enforce the containment refuses to start methods), with CPU-time,
// wall-clock and memory limits from the new config block; exceeding a limit ends
// the run failed naming the limit (D4).
func TestA4_I2_SandboxedRunOfflineLimitedRefusesIfUnenforceable(t *testing.T) {
	a4Pending(t, a4T2, "no domain.SandboxedPythonRun, no methods config block")
	a4RequireField(t, KernelServices{}, "SandboxedPythonRun")
	a4RequireField(t, config.ExecutionConfig{}, "Methods")
	// Intended (real pyenv + sandbox, synthetic staged files):
	//   script opens a TCP connection to 127.0.0.1:<listening port> -> refused
	//     inside the run, the attempt logged; run succeeds only if the script
	//     handles the error;
	//   host whose sandbox reports the kernel-only tier unenforceable (fake
	//     capability probe) -> the port refuses to start, no process spawned;
	//   busy loop with cpu limit 1s -> failed, cause "cpu_time";
	//   sleep 10s with wall limit 1s -> failed, cause "wall_clock";
	//   allocate 2x the memory limit -> failed, cause "memory";
	//   OPENBLAS_NUM_THREADS and OMP_NUM_THREADS are "1" inside the run;
	//   queue: max_concurrent 2, five runs -> never more than 2 at once.
	t.Fatal("ADR-0164 I2: not implemented")
}

// I3 Inputs reach the run only as a staged snapshot written by the kernel after
// the access fence (ADR-0161 series and as-of reads, or an A5 manifest), under
// declared size caps; the run cannot reach the database or the substrate; the
// staged directory is deleted after each run (D4).
func TestA4_I3_InputsOnlyAsStagedFencedSnapshot(t *testing.T) {
	a4Pending(t, a4T2+" + "+a4M19, "no sandboxed run; no fenced series-read port to stage from")
	// Intended: stage a synthetic series (later: a fenced series read as a
	// principal) -> the script sees exactly the staged files; an input over the
	// declared cap -> refused before launch; the script tries the Postgres DSN,
	// the kernel socket and the substrate URL -> all fail; after the run (success
	// and failure) the staged and working directories no longer exist.
	t.Fatal("ADR-0164 I3: not implemented")
}

// X1 A crashed, killed or timed-out run is failed with the cause; a run that
// returns outputs violating the declared schema is failed; failed runs are never
// cached (D5).
func TestA4_X1_FailedRunsCarryCauseAndAreNeverCached(t *testing.T) {
	a4Pending(t, a4T2+" + "+a4T8, "no sandboxed run; no computation cache")
	// Intended: script exits 3 -> failed "exit 3"; killed (process tree) ->
	// failed "killed"; wall timeout -> failed "wall_clock"; outputs
	// {"mean": "abc"} against declared {mean: number} -> failed "schema: mean";
	// repeating each identical request runs again (no cached failure).
	t.Fatal("ADR-0164 X1: not implemented")
}

// I7 Long-running mode: a worker started for one artifact set stays offline and
// within its limits across batches, returns per-batch typed outputs identical to a
// one-shot run on the same rows, and is restarted on artifact change, crash or
// limit breach (D4).
func TestA4_I7_LongRunningWorker(t *testing.T) {
	a4Pending(t, a4T12, "no long-running mode of the sandboxed run")
	// Intended: start a worker for artifact set A (a pickled scorer); send 10
	// batches -> each batch's outputs == a one-shot run on the same rows; a
	// connection attempt inside fails; per-batch wall and total memory limits
	// enforced; replace artifact set A by B -> worker restarted before the next
	// batch; kill the worker -> restarted; the worker counts against the
	// per-host concurrency limit.
	t.Fatal("ADR-0164 I7: not implemented")
}

// I8 Artifact outputs: declared artifacts become run-ledger entries classified
// from the run's inputs with the computation record as provenance; an undeclared
// or over-100 MiB artifact makes the run failed (D4).
func TestA4_I8_ArtifactOutputsBecomeLedgerEntries(t *testing.T) {
	a4Pending(t, a4T12, "no artifact outputs of the sandboxed run")
	// Intended: a run declaring artifact "model.pkl" writes it -> one run-ledger
	// entry, classification = the inputs' classification, provenance = the
	// computation record, never inlined as JSON; an extra undeclared file ->
	// failed naming it; a declared artifact of 101 MiB -> failed naming the cap.
	t.Fatal("ADR-0164 I8: not implemented")
}

// X3 A long-running worker that crashes or breaches a limit mid-batch returns no
// partial outputs for that batch and is restarted by the kernel; a request
// against a worker whose artifact set changed is refused until it restarts (D4).
func TestA4_X3_WorkerCrashMidBatch(t *testing.T) {
	a4Pending(t, a4T12, "no long-running mode of the sandboxed run")
	// Intended: the worker crashes after scoring half a batch -> the caller
	// receives an error and no rows for that batch; the next batch is served by a
	// restarted worker; artifact set changed while a request is queued -> that
	// request refused ("artifact set changed; restarting") until restart.
	t.Fatal("ADR-0164 X3: not implemented")
}
