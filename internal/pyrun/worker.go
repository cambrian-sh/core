package pyrun

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/sandbox"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

// The long-running mode (ADR-0164 D4 revision 3; ADR-0165 D7 scoring workers):
// the same containment, limits and environment as a one-shot run, but the
// process stays up for one declared artifact set and scores batches the kernel
// sends it.
//
// Protocol: run.json carries mode "worker"; the bootstrap loads the entry point
// (module or main.py, run_name "cambrian_worker"), takes its score(rows),
// writes {"ready": true} on the protocol stream (the process's original
// stdout; user prints go to stderr), then answers each request line
// {"id": n, "rows": [...]} with {"id": n, "outputs": {...}} or
// {"id": n, "error": "..."}.
//
// Lifecycle: one worker per key. A worker holds one concurrency slot for its
// whole life (it counts against max_concurrent), takes batches one at a time,
// and is stopped when its artifact set is replaced, when it has been idle for
// WorkerIdle, or at Close. A crash, a limit breach (total memory; the per-batch
// wall clock) or an error raised by score ends the batch with no outputs and
// the process; the next batch starts a fresh one. A worker has no CPU-time
// control: its CPU time accumulates over its life (the per-batch wall clock
// bounds a runaway batch instead).

type worker struct {
	r            *Runner
	key, version string

	// mu serialises batches, starts and stops.
	mu sync.Mutex
	// retired: replaced by another artifact set, idle-stopped or closed.
	// Requests still queued on mu are refused; set without mu.
	retired atomic.Bool

	// guarded by mu
	hasSlot     bool
	proc        *workerProc
	idle        *time.Timer
	containment string
}

type workerProc struct {
	l       *sandbox.Launched
	stdin   io.WriteCloser
	lines   chan []byte   // protocol lines; closed at EOF
	quit    chan struct{} // stops the reader
	done    chan struct{} // closed after Wait
	waitErr error
	stderr  *tail
	staged  domain.StagedCall
	workdir string
	nextID  int64
	readers sync.WaitGroup
}

// workerFor returns the worker serving key at version, retiring one that
// serves another version.
func (r *Runner) workerFor(key, version string) (*worker, error) {
	r.workersMu.Lock()
	defer r.workersMu.Unlock()
	if r.closed {
		return nil, errors.New("the sandboxed Python run is shut down")
	}
	w := r.workers[key]
	if w != nil && w.version == version {
		return w, nil
	}
	if w != nil {
		w.retire()
	}
	w = &worker{r: r, key: key, version: version}
	r.workers[key] = w
	return w, nil
}

// retire marks w replaced; when no batch is in flight its process stops now,
// else the batch in flight stops it when it ends.
func (w *worker) retire() {
	w.retired.Store(true)
	if w.mu.TryLock() {
		w.shutdownLocked()
		w.mu.Unlock()
	}
}

// shutdownLocked stops the process, the idle timer and gives the slot back.
func (w *worker) shutdownLocked() {
	if w.idle != nil {
		w.idle.Stop()
		w.idle = nil
	}
	if w.proc != nil {
		w.proc.stop()
		w.proc = nil
	}
	if w.hasSlot {
		w.hasSlot = false
		w.r.release()
	}
}

// idleStop is the idle timer's end of a worker.
func (w *worker) idleStop() {
	w.r.workersMu.Lock()
	if w.r.workers[w.key] == w {
		delete(w.r.workers, w.key)
	}
	w.r.workersMu.Unlock()
	w.retired.Store(true)
	w.mu.Lock()
	w.shutdownLocked()
	w.mu.Unlock()
}

// Close stops every worker (kernel shutdown). Idempotent.
func (r *Runner) Close() error {
	r.workersMu.Lock()
	r.closed = true
	ws := make([]*worker, 0, len(r.workers))
	for _, w := range r.workers {
		ws = append(ws, w)
	}
	r.workers = map[string]*worker{}
	r.workersMu.Unlock()
	for _, w := range ws {
		w.retired.Store(true)
		w.mu.Lock()
		w.shutdownLocked()
		w.mu.Unlock()
	}
	return nil
}

func validateBatch(req domain.SandboxedBatchRequest) error {
	if err := validate(domain.SandboxedRunRequest{Kind: req.Kind, Module: req.Module, Script: req.Script,
		Outputs: req.Outputs, Limits: req.Limits}); err != nil {
		return err
	}
	if req.Worker == "" || req.ArtifactSet.Version == "" {
		return errors.New("a batch names its worker and its artifact set version")
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(req.Rows, &rows); err != nil {
		return errors.New("rows must be a JSON array")
	}
	for _, f := range req.ArtifactSet.Files {
		if f.Name == ParametersFile {
			return fmt.Errorf("input file name %q is reserved", ParametersFile)
		}
	}
	return nil
}

func batchRefused(res domain.SandboxedBatchResult, cause string, err error) (domain.SandboxedBatchResult, error) {
	res.Status, res.Cause = domain.SandboxedRunRefused, cause
	return res, fmt.Errorf("%w: %s: %v", domain.ErrSandboxedRunRefused, cause, err)
}

func batchFailed(res domain.SandboxedBatchResult, cause string) (domain.SandboxedBatchResult, error) {
	res.Status, res.Cause = domain.SandboxedRunFailed, cause
	return res, fmt.Errorf("%w: %s", domain.ErrSandboxedRunFailed, cause)
}

// RunBatch implements domain.SandboxedPythonRun (the long-running mode).
func (r *Runner) RunBatch(ctx context.Context, req domain.SandboxedBatchRequest) (domain.SandboxedBatchResult, error) {
	var res domain.SandboxedBatchResult
	if err := validateBatch(req); err != nil {
		return batchRefused(res, domain.SandboxedCauseInvalid, err)
	}
	w, err := r.workerFor(req.Worker, req.ArtifactSet.Version)
	if err != nil {
		return batchRefused(res, domain.SandboxedCauseUnavailable, err)
	}
	queued := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.retired.Load() {
		w.shutdownLocked()
		return batchRefused(res, domain.SandboxedCauseArtifactSetChanged,
			fmt.Errorf("worker %s no longer serves artifact set %s; it is restarting for another", req.Worker, req.ArtifactSet.Version))
	}
	if w.idle != nil {
		w.idle.Stop()
		w.idle = nil
	}
	if !w.hasSlot {
		if cause, err := r.acquire(ctx); err != nil {
			return batchRefused(res, cause, err)
		}
		w.hasSlot = true
	}
	res.QueueWait = time.Since(queued)
	start := time.Now()
	res, err = w.batchLocked(ctx, req, res)
	res.Duration = time.Since(start)
	if w.retired.Load() {
		w.shutdownLocked()
	} else {
		w.idle = time.AfterFunc(r.o.WorkerIdle, w.idleStop)
	}
	if err != nil {
		slog.Info("sandboxed Python worker batch did not succeed", "worker", req.Worker, "artifact_set", req.ArtifactSet.Version,
			"status", res.Status, "cause", res.Cause, "restarted", res.Restarted,
			"error_tail", domain.SandboxedErrorTail(res.Stderr)) // ENG-3252
	}
	return res, err
}

// batchLocked runs one batch, starting the process first when none is up.
func (w *worker) batchLocked(ctx context.Context, req domain.SandboxedBatchRequest, res domain.SandboxedBatchResult) (domain.SandboxedBatchResult, error) {
	r := w.r
	limits := r.limitsFor(domain.SandboxedRunLimits{WallClock: req.Limits.WallClock, MemoryMB: req.Limits.MemoryMB})
	batchWall := r.o.WorkerBatchWallClock
	if req.Limits.WallClock > 0 && req.Limits.WallClock < batchWall {
		batchWall = req.Limits.WallClock
	}
	if w.proc == nil {
		p, containment, cause, err := r.startWorker(ctx, req, limits)
		res.Containment = containment
		if err != nil {
			if cause == "" {
				return batchFailed(res, err.Error())
			}
			return batchRefused(res, cause, err)
		}
		w.proc, w.containment, res.Restarted = p, containment, true
	}
	res.Containment = w.containment
	p := w.proc
	p.nextID++
	id := p.nextID
	line, err := json.Marshal(map[string]any{"id": id, "rows": req.Rows})
	if err != nil {
		return batchRefused(res, domain.SandboxedCauseInvalid, err)
	}
	// From here any failure ends the process: no partial outputs, and the
	// next batch gets a fresh one.
	fail := func(cause string) (domain.SandboxedBatchResult, error) {
		res.Stderr = p.stderr.String()
		p.stop()
		w.proc = nil
		return batchFailed(res, cause)
	}
	if _, err := p.stdin.Write(append(line, '\n')); err != nil {
		<-p.doneOrSoon()
		return fail(p.exitCause("the worker stopped taking batches: " + err.Error()))
	}
	timer := time.NewTimer(batchWall)
	defer timer.Stop()
	for {
		select {
		case l, ok := <-p.lines:
			if !ok {
				<-p.doneOrSoon()
				return fail(p.exitCause("the worker closed its protocol stream"))
			}
			var ans struct {
				ID      int64           `json:"id"`
				Outputs json.RawMessage `json:"outputs"`
				Error   string          `json:"error"`
			}
			if json.Unmarshal(l, &ans) != nil || ans.ID != id {
				return fail(domain.SandboxedCauseBatchError + ": the worker answered out of protocol")
			}
			if ans.Error != "" {
				return fail(domain.SandboxedCauseBatchError + ": " + ans.Error)
			}
			out, cause := ValidateOutputs(ans.Outputs, req.Outputs)
			res.Stderr = p.stderr.String()
			if cause != "" {
				return batchFailed(res, cause) // a contract violation, not a crash: the process stays
			}
			res.Status, res.Outputs = domain.SandboxedRunSucceeded, out
			return res, nil
		case <-p.done:
			return fail(p.exitCause("the worker exited mid-batch"))
		case <-timer.C:
			return fail(fmt.Sprintf("%s: the batch exceeded its %s wall-clock limit", domain.SandboxedCauseWallClock, batchWall))
		case <-ctx.Done():
			return fail(fmt.Sprintf("%s: the caller cancelled the batch (%v)", domain.SandboxedCauseKilled, ctx.Err()))
		}
	}
}

// startWorker stages the artifact set and launches the process; it returns
// once the entry point has loaded and said ready. cause is set for a refusal
// (nothing left running), "" for a start that failed after launch.
func (r *Runner) startWorker(ctx context.Context, req domain.SandboxedBatchRequest, limits domain.SandboxedRunLimits) (*workerProc, string, string, error) {
	interp, err := r.o.Python.Interpreter()
	if err != nil {
		return nil, "", domain.SandboxedCauseUnavailable, err
	}
	files := append(append([]domain.SandboxedRunFile(nil), req.ArtifactSet.Files...),
		domain.SandboxedRunFile{Name: ParametersFile, Data: []byte("{}")})
	staged, err := r.o.Stager.StageSnapshot(ctx, files, req.ArtifactSet.LedgerInputs)
	if err != nil {
		return nil, "", domain.SandboxedCauseInputs, err
	}
	inputs := stagedinputs.InputsDir(staged)
	limits.CPUTime = 0
	spec, err := r.spec(req.Kind, limits, interp, inputs)
	if err != nil {
		staged.Cleanup()
		return nil, "", domain.SandboxedCauseInvalid, err
	}
	workdir := sandbox.WorkdirFor(spec.Policy, spec)
	cleanup := func() {
		staged.Cleanup()
		_ = os.RemoveAll(workdir)
	}
	if err := layOutMode(workdir, req.Module, req.Script, string(req.Kind), req.Label, "worker", inputs, stagedinputs.Files(staged), r.o.ModulePaths); err != nil {
		cleanup()
		return nil, "", domain.SandboxedCauseInvalid, err
	}
	p := &workerProc{lines: make(chan []byte, 1), quit: make(chan struct{}), done: make(chan struct{}),
		stderr: &tail{max: 64 << 10}, staged: staged, workdir: workdir}
	var stdout io.ReadCloser
	cmd := sandbox.Command{Path: interp.Path, Args: []string{"-s", "-P", "-B", "-c", bootstrap}, Env: runEnv()}
	l, rep, err := sandbox.StartCmd(ctx, spec, cmd, func(c *exec.Cmd) error {
		var perr error
		if p.stdin, perr = c.StdinPipe(); perr != nil {
			return perr
		}
		if stdout, perr = c.StdoutPipe(); perr != nil {
			return perr
		}
		c.Stderr = p.stderr
		return nil
	})
	containment := rep.Summary()
	if err != nil {
		cleanup()
		var ref *sandbox.RefusedError
		if errors.As(err, &ref) {
			return nil, containment, domain.SandboxedCauseUnenforced, err
		}
		return nil, containment, domain.SandboxedCauseUnavailable, err
	}
	p.l = l
	p.readers.Add(1)
	go p.read(stdout, int(r.o.MaxOutputBytes))
	go func() {
		p.waitErr = l.Cmd.Wait()
		close(p.done)
	}()
	// The entry point loads (imports, unpickles the model) before ready; that
	// is bounded by the one-shot wall clock, not the per-batch one.
	timer := time.NewTimer(r.o.Limits.WallClock)
	defer timer.Stop()
	select {
	case line, ok := <-p.lines:
		var ready struct {
			Ready bool `json:"ready"`
		}
		if ok && json.Unmarshal(line, &ready) == nil && ready.Ready {
			return p, containment, "", nil
		}
		if ok {
			p.stop()
			return nil, containment, "", errors.New(domain.SandboxedCauseBatchError + ": the worker did not say ready")
		}
		<-p.doneOrSoon()
		cause := p.exitCause("the worker exited while loading its entry point")
		p.stop()
		return nil, containment, "", errors.New(cause)
	case <-timer.C:
		p.stop()
		return nil, containment, "", fmt.Errorf("%s: the worker did not load within %s", domain.SandboxedCauseWallClock, r.o.Limits.WallClock)
	case <-ctx.Done():
		p.stop()
		return nil, containment, "", fmt.Errorf("%s: the caller cancelled while the worker loaded (%v)", domain.SandboxedCauseKilled, ctx.Err())
	}
}

// read forwards protocol lines until EOF or stop.
func (p *workerProc) read(stdout io.Reader, max int) {
	defer p.readers.Done()
	defer close(p.lines)
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), max+1)
	for sc.Scan() {
		b := append([]byte(nil), sc.Bytes()...)
		select {
		case p.lines <- b:
		case <-p.quit:
			return
		}
	}
}

// doneOrSoon waits briefly for the process to be reaped after its streams
// closed, so the exit status and kill reason are known.
func (p *workerProc) doneOrSoon() <-chan struct{} {
	c := make(chan struct{})
	go func() {
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
		}
		close(c)
	}()
	return c
}

// exitCause names why the process ended (the sandbox's kill reason, the exit
// status), else fallback.
func (p *workerProc) exitCause(fallback string) string {
	select {
	case <-p.done:
		// A worker has no CPU-time limit (spec: CPUTimeSec 0).
		if c := exitCause(p.waitErr, p.l.KillReason(), p.stderr.String(), false); c != "" {
			return c
		}
	default:
		if c := p.l.KillReason(); c != "" {
			return c
		}
	}
	return domain.SandboxedCauseKilled + ": " + fallback
}

// stop kills the tree and frees everything the process held. Idempotent
// enough for the single owner (the worker, under its mutex).
func (p *workerProc) stop() {
	_ = p.l.Kill()
	<-p.done
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
	select {
	case <-p.quit:
	default:
		close(p.quit)
	}
	p.readers.Wait()
	p.l.Release()
	p.staged.Cleanup()
	_ = os.RemoveAll(p.workdir)
}
