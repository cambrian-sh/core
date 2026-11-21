package app

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/pyrun"
	"github.com/cambrian-sh/core/internal/sandbox"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

// newSandboxedPythonRun composes the one sandboxed Python run (ADR-0164 D4,
// ENG-2358) — KernelServices.SandboxedPythonRun — from the parts that already
// exist: the kernel-managed Python env (env), the tiered sandbox and the
// staged-inputs stager. Never nil: a run that cannot be composed (no managed
// env on this host) refuses every request with the reason.
//
// The containment is fixed, not configured: both tiers deny the network
// (kernel-only, here with no kernel socket either: a run talks to nobody),
// confine writes to the run's own working directory, hide the kernel's state
// (the same hide list every confined agent gets, ADR-0157 D1) and refuse when
// any wanted control is unavailable on this host. Methods run at the
// first-party tier, exploratory code at the third-party tier, each in its own
// launch (ADR-0164 D6). The runner is native only: the docker runner's image
// would not carry the managed environment at its host path.
// sandboxedRun is the run plus its shutdown: Close stops the long-running
// workers (Kernel.Shutdown).
type sandboxedRun interface {
	domain.SandboxedPythonRun
	Close() error
}

// ledger is the enforced reader ledger-id inputs are staged through;
// artifacts the classifying writer declared artifact outputs are recorded
// with (both late-bound: the ledger is wired with the tool plane).
// pluginModules are the plugins' read-only Python package folders
// (Registry.AddSandboxModulePath), appended after execution.methods.module_paths
// (ENG-2586).
func newSandboxedPythonRun(cfg *config.Config, env pythonEnvGate, ledger domain.LedgerReader, artifacts domain.LedgerWriter, pluginModules []string) sandboxedRun {
	m := cfg.Execution.Methods.WithDefaults()
	limits := domain.SandboxedRunLimits{CPUTime: m.CPUTime(), WallClock: m.WallClock(), MemoryMB: m.MemoryMB}
	policy := methodsSandboxPolicy(cfg, m)
	stager := stagedinputs.New(stagedinputs.Config{
		Root: filepath.Join(m.WorkRoot, "staged"), MaxFiles: m.MaxInputFiles, MaxTotalBytes: m.MaxInputBytes,
		// ADR-0165 D2: dataset parts are staged into the run by read-only link,
		// up to execution.datasets.max_staged_bytes.
		MaxDatasetBytes: cfg.Execution.Datasets.StagedCap(),
	}, ledger)
	var python pyrun.InterpreterSource
	if env != nil {
		python = env
	}
	r, err := pyrun.New(pyrun.Options{
		Policy: policy, Python: python, Stager: stager, Limits: limits,
		MaxConcurrent: m.MaxConcurrent, MaxQueued: m.MaxQueued, MaxOutputBytes: m.MaxOutputBytes,
		Ledger: artifacts, MaxArtifactBytes: m.MaxArtifactBytes,
		WorkerBatchWallClock: m.WorkerBatchWallClock(), WorkerIdle: m.WorkerIdle(),
		ModulePaths: modulePaths(m.ModulePaths, pluginModules),
	})
	if err != nil {
		slog.Error("ADR-0164 D4: sandboxed Python run unavailable; every run is refused", "err", err)
		return pyrun.Unavailable(err).(sandboxedRun)
	}
	slog.Info("ADR-0164 D4: sandboxed Python run composed (offline, kernel-only tier, refuse if unenforceable)",
		"work_root", m.WorkRoot, "cpu_time_sec", m.CPUTimeSec, "wall_clock_sec", m.WallClockSec,
		"memory_mb", m.MemoryMB, "max_concurrent", m.MaxConcurrent, "max_queued", m.MaxQueued,
		"module_paths", modulePaths(m.ModulePaths, pluginModules))
	return r
}

// modulePaths is the configured module folders, then the plugins', cleaned and
// without repeats.
func modulePaths(configured, plugins []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range append(append([]string(nil), configured...), plugins...) {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// ledgerReaderHolder is the methods stager's run-ledger reader, late-bound
// like runLedgerHolder: the ledger is wired with the tool plane, after plugin
// Build. Bound to the ENFORCED reader (authz.EnforcingLedger), never the raw
// store; unbound (ledger off, or before the tool plane), a ledger-id input is
// refused.
type ledgerReaderHolder struct {
	r atomic.Pointer[domain.LedgerReader]
}

func (h *ledgerReaderHolder) bind(r domain.LedgerReader) {
	if r == nil {
		return
	}
	h.r.Store(&r)
}

func (h *ledgerReaderHolder) Get(ctx context.Context, id string) (*domain.LedgerEntry, error) {
	p := h.r.Load()
	if p == nil || *p == nil {
		return nil, domain.ErrRunLedgerUnavailable
	}
	return (*p).Get(ctx, id)
}

func (h *ledgerReaderHolder) Find(ctx context.Context, q domain.LedgerQuery) ([]domain.LedgerEntry, error) {
	p := h.r.Load()
	if p == nil || *p == nil {
		return nil, domain.ErrRunLedgerUnavailable
	}
	return (*p).Find(ctx, q)
}

// GetMeta and LinkBody pass link staging (ADR-0165 D2) through to the bound
// enforced reader; one that cannot link answers ErrLedgerLinkUnsupported and the
// stager falls back to a copy within its byte cap.
func (h *ledgerReaderHolder) GetMeta(ctx context.Context, id string) (*domain.LedgerEntry, error) {
	p := h.r.Load()
	if p == nil || *p == nil {
		return nil, domain.ErrRunLedgerUnavailable
	}
	if lk, ok := (*p).(domain.LedgerBodyLinker); ok {
		return lk.GetMeta(ctx, id)
	}
	e, err := (*p).Get(ctx, id)
	if e != nil {
		e.Body = nil
	}
	return e, err
}

func (h *ledgerReaderHolder) LinkBody(ctx context.Context, id, dst string) (*domain.LedgerEntry, error) {
	p := h.r.Load()
	if p == nil || *p == nil {
		return nil, domain.ErrRunLedgerUnavailable
	}
	if lk, ok := (*p).(domain.LedgerBodyLinker); ok {
		return lk.LinkBody(ctx, id, dst)
	}
	return nil, domain.ErrLedgerLinkUnsupported
}

var (
	_ domain.LedgerReader     = (*ledgerReaderHolder)(nil)
	_ domain.LedgerBodyLinker = (*ledgerReaderHolder)(nil)
)

// methodsSandboxPolicy is the sandboxed run's sandbox policy: two kernel-only
// tiers (first-party for methods, third-party for exploratory code) that deny
// the network, confine writes, hide the kernel's state and refuse when any of
// that is unavailable, with execution.methods' limits (m has its defaults).
func methodsSandboxPolicy(cfg *config.Config, m config.MethodsConfig) *sandbox.Policy {
	sb := cfg.Execution.Agents.Sandbox
	agentRoot := sb.WorkRoot
	if agentRoot == "" {
		if d, err := os.UserCacheDir(); err == nil && d != "" {
			agentRoot = filepath.Join(d, "cambrian", "agents")
		}
	}
	var hide []string
	for _, p := range append(append(append([]string{sb.KernelDir}, sb.KernelStatePaths...), sb.HidePaths...), agentRoot, m.WorkRoot) {
		if p = strings.TrimSpace(p); p != "" {
			hide = append(hide, absOr(p))
		}
	}
	rootUnix := runtime.GOOS != "windows" && os.Geteuid() == 0
	tier := func(lowPriv bool) sandbox.TierPolicy {
		return sandbox.TierPolicy{OnUnavailable: sandbox.OnUnavailableRefuse, Runner: sandbox.RunnerNative,
			ConfineFS: true, HideState: true, DenyNetwork: true, LowPrivilege: lowPriv,
			MemoryMB: m.MemoryMB, CPUTimeSec: m.CPUTimeSec, MaxProcesses: m.MaxProcesses, MaxTasks: m.MaxTasks,
			ScratchMB: m.ScratchMB}
	}
	return &sandbox.Policy{
		DefaultTier: sandbox.TierThirdParty,
		Tiers: map[sandbox.Tier]sandbox.TierPolicy{
			sandbox.TierFirstParty: tier(rootUnix),
			sandbox.TierThirdParty: tier(true),
		},
		WorkRoot:     filepath.Join(m.WorkRoot, "runs"),
		WorkdirEnv:   pyrun.WorkdirEnv(runtime.GOOS),
		BwrapPath:    cfg.MCP.Sandbox.BwrapPath,
		CgroupParent: cfg.MCP.Sandbox.CgroupParent,
		HidePaths:    hide,
	}
}
