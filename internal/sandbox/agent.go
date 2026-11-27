package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

// The non-stdio launch (ADR-0157 D1/D2, stage S1): a kernel-spawned AGENT runs
// under the same Policy, runners and Report as an MCP server, but it does not
// speak over stdin/stdout. It serves a unix socket and its stdout/stderr are
// log lines, so the caller keeps exec.Cmd semantics: it attaches its own pipes
// before the start (prepare), owns the one Wait (crash detection), and calls
// Release once the process has exited.
//
// What only an agent has travels in Spec.Agent:
//   - a per-instance socket directory, shown at its own path so the kernel and
//     the agent name the same socket (D2.6: the --socket argv contract is
//     unchanged);
//   - path binds: the agent's code and runtime (read-only), and the paths its
//     manifest declared and the operator's allowlist_cap admitted (D1.2).
//
// The policy's HidePaths are the D1 hide-list; a tier that wants hide_state
// gets them unreadable where the runner can do that (bubblewrap, docker), and
// reported MISSING where it cannot (Windows low integrity confines writes only).

// AgentSpec is the agent half of a Spec.
type AgentSpec struct {
	// SocketDir is the instance's socket directory (created by the caller).
	SocketDir string
	// Binds are shown to the agent at their own path.
	Binds []Bind
	// DockerUser is the docker runner's --user ("" ⇒ 65534:65534): a separate
	// non-root identity, never the kernel's (D2.1).
	DockerUser string
	// Ephemeral removes the instance's workdir (its scratch) on Release (D1.2).
	Ephemeral bool
	// Identity is the agent's stable id (ServerID is per instance). Runners
	// whose grants outlive one instance scope a declared path to it: the
	// Windows AppContainer grants a Private bind to this agent's own
	// capability, never to every agent (ADR-0157 S5). "" means ServerID.
	Identity string
	// RuntimeCapability is the shared runtime capability the instance holds:
	// on Windows the AppContainer token carries it, and every kernel-known
	// (not Private) read bind is granted to it. "" means RuntimeAgents. The
	// kernel's sandboxed Python runs use RuntimePythonRun (ENG-3074): a run
	// that held the agents' capability could read every folder any agent was
	// granted — agents/, prompts/, skills/ inside the hidden kernel
	// directory —, so its hide_state check failed and every method run was
	// refused. The other runners bind by path and ignore it.
	RuntimeCapability RuntimeCapability
}

// RuntimeCapability names a shared runtime capability (a closed set: a launch
// naming any other is refused).
type RuntimeCapability string

const (
	// RuntimeAgents is the capability every kernel-spawned agent holds
	// (ADR-0157 S5): agents/, prompts/, skills/, plugin profile and skill
	// folders and the managed Python generation are granted to it.
	RuntimeAgents RuntimeCapability = "cambrianAgentRuntime"
	// RuntimePythonRun is the capability every sandboxed Python run holds
	// (ADR-0164 D4; ENG-3074): only the managed Python generation and the
	// method module folders are granted to it, never an agent's read paths.
	RuntimePythonRun RuntimeCapability = "cambrianPythonRunRuntime"
)

// ErrUnknownRuntimeCapability is returned by StartCmd for a spec naming a
// runtime capability outside the closed set.
var ErrUnknownRuntimeCapability = errors.New("sandbox: unknown runtime capability")

// runtimeCapability resolves the spec's runtime capability ("" ⇒ agents).
func (a *AgentSpec) runtimeCapability() (RuntimeCapability, error) {
	switch a.RuntimeCapability {
	case "", RuntimeAgents:
		return RuntimeAgents, nil
	case RuntimePythonRun:
		return RuntimePythonRun, nil
	}
	return "", fmt.Errorf("%w %q", ErrUnknownRuntimeCapability, string(a.RuntimeCapability))
}

// Bind is one path an agent sees at its own path: read-only unless Write.
type Bind struct {
	Path  string
	Write bool
	// Private marks a manifest-declared path: only this agent may reach it.
	// Kernel-known runtime paths (code, interpreter, agents/, prompts/,
	// skills/) are shared by every agent. Bubblewrap and docker show each
	// instance only its own binds anyway; the Windows AppContainer runner,
	// whose grants are ACEs on the path, needs the distinction.
	Private bool
	// Granted marks a kernel-known read-only tree that already carries the
	// grant of the spec's runtime capability on its root, inherited by every
	// file because it was set before the tree was filled: the kernel-managed
	// Python generation (ADR-0157 D7.7.5, pyenv's PrepareGeneration for the
	// agents, PreparePythonRun for the Python runs). The AppContainer runner
	// then checks the root's ACE only and skips the per-file walk; the other
	// runners treat it as any read-only bind.
	Granted bool
}

// Launched is one agent process started by StartCmd.
type Launched struct {
	// Cmd is the started command: the caller Waits on it (once) and reads the
	// pipes its prepare attached. Under bubblewrap or docker it is the wrapper
	// (bwrap / the docker CLI); Kill stops the whole contained tree.
	Cmd     *exec.Cmd
	h       osHandle
	report  Report
	workdir string
	remove  bool
	once    sync.Once
	// watch is the agent limit watch (limits_watch.go, ENG-2112); nil when
	// the launch has nothing for it to watch.
	watch *limitWatch
}

// Report is the launch's effective containment.
func (l *Launched) Report() Report { return l.report }

// Workdir is the instance's scratch directory on the host.
func (l *Launched) Workdir() string { return l.workdir }

// Kill stops the whole contained tree. Idempotent.
func (l *Launched) Kill() error { return l.h.kill() }

// KillReason is why the sandbox killed the tree over a limit ("" if it did
// not): the limit watch's reason (scratch quota; on Linux the process count or
// tree memory), else the OS's (a Windows job memory, CPU-time or process limit).
func (l *Launched) KillReason() string {
	if r := l.watch.killReason(); r != "" {
		return r
	}
	return l.h.limitReason()
}

// scratchReclaimer is a handle whose runner leaves the instance's scratch
// with files the kernel's uid may not read or remove (the docker runner as a
// non-root kernel, ENG-2031) and can hand it back.
type scratchReclaimer interface {
	reclaimScratch(ctx context.Context, workdir string) error
}

// Reclaim hands the exited instance's scratch back to the kernel: call it
// after the process has exited and before reading out/ (ADR-0157 D5.1) and
// Release. A no-op for runners whose files the kernel can always read. On
// failure the scratch is KEPT — Release will not remove it — so nothing the
// agent left is dropped unseen, and the error names where it is.
func (l *Launched) Reclaim(ctx context.Context) error {
	r, ok := l.h.(scratchReclaimer)
	if !ok || l.workdir == "" {
		return nil
	}
	if err := r.reclaimScratch(ctx, l.workdir); err != nil {
		l.remove = false
		return fmt.Errorf("sandbox: the scratch of %s was not handed back to the kernel and is kept at %s: %w",
			l.report.ServerID, l.workdir, err)
	}
	return nil
}

// Release kills what is left of the tree, frees OS resources (job object,
// cgroup, container) and removes an ephemeral scratch directory. Call it after
// the process has exited (or to end it). Idempotent.
func (l *Launched) Release() {
	l.once.Do(func() {
		l.watch.close()
		if err := l.h.kill(); err != nil {
			slog.Debug("sandbox: kill on release", "agent", l.report.ServerID, "err", err)
		}
		l.h.release()
		if l.remove && l.workdir != "" {
			if err := os.RemoveAll(l.workdir); err != nil {
				slog.Warn("sandbox: agent scratch directory not removed", "agent", l.report.ServerID,
					"dir", l.workdir, "err", err)
			}
		}
	})
}

// ErrNotAgent is returned by StartCmd for a spec without Spec.Agent.
var ErrNotAgent = errors.New("sandbox: StartCmd needs an agent spec (Spec.Agent)")

// StartCmd launches c under spec's containment WITHOUT taking its stdio: the
// non-stdio Start variant for kernel-spawned agents (ADR-0157 D2). prepare runs
// on the built command before it starts (attach StdoutPipe/StderrPipe there);
// the caller then owns Cmd.Wait and must call Release after the exit. A spec
// whose tier refuses a missing control returns *RefusedError and starts nothing.
func StartCmd(ctx context.Context, spec Spec, c Command, prepare func(*exec.Cmd) error) (*Launched, Report, error) {
	if spec.Agent == nil {
		return nil, Report{}, ErrNotAgent
	}
	if _, err := spec.Agent.runtimeCapability(); err != nil {
		return nil, Report{ServerID: spec.ServerID, Tier: spec.Tier}, err
	}
	spec, p := spec.effective()
	if p.Disabled {
		return nil, Report{ServerID: spec.ServerID, Tier: spec.Tier, Disabled: true},
			errors.New("sandbox: StartCmd with a disabled policy (the caller launches uncontained itself)")
	}
	runner, rep, tp := choose(ctx, spec, p, c)
	if rep.Refused {
		return nil, rep, &RefusedError{Report: rep}
	}
	if kept, skipped := privateTmpSafe(spec.Agent.Binds); len(skipped) > 0 {
		a := *spec.Agent // the caller's spec is not changed
		a.Binds = kept
		spec.Agent = &a
		for _, s := range skipped {
			rep.Notes = append(rep.Notes, "bind "+s+" skipped: it would cover the agent's private /tmp")
		}
	}
	workdir, err := prepareWorkdir(p, spec)
	if err != nil {
		return nil, rep, fmt.Errorf("sandbox: workdir for %s: %w", spec.ServerID, err)
	}
	var l *Launched
	start := func(cmd *exec.Cmd, post func() (osHandle, error)) error {
		if prepare != nil {
			if err := prepare(cmd); err != nil {
				return err
			}
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		h, err := post()
		if err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return err
		}
		l = &Launched{Cmd: cmd, h: h, report: rep, workdir: workdir, remove: spec.Agent.Ephemeral}
		// ENG-2112: exceeding a limit kills the instance. The scratch quota is
		// watched only where the plan reports it enforced.
		wtp := tp
		if !slices.Contains(rep.Enforced, ControlScratch) {
			wtp.ScratchMB = 0
		}
		l.watch = startLimitWatch(wtp, workdir, cmd.Process.Pid, p.LimitPoll, h.kill)
		return nil
	}
	if err := runnerStart(ctx, runner, p, spec, tp, c, workdir, start); err != nil {
		if spec.Agent.Ephemeral {
			_ = os.RemoveAll(workdir)
		}
		return nil, rep, err
	}
	return l, rep, nil
}

// CoversPrivateTmp reports whether a bind at path would cover the agent's
// private /tmp: "/", "/tmp" or "/tmp/work", in slash form (ENG-1969).
// Bubblewrap mounts a fresh tmpfs at /tmp and the instance's workdir at
// /tmp/work inside it; a read-only bind of /tmp (or of /) laid over that makes
// the workdir mount fail and the agent never starts, and would show the host's
// /tmp to the agent besides. Docker's --tmpfs /tmp clashes the same way. Such a
// bind is never made; a caller that needs something under it binds that
// subdirectory instead (agentmgr binds an interpreter's own directory).
func CoversPrivateTmp(path string) bool {
	if path == "" {
		return false
	}
	switch filepath.ToSlash(filepath.Clean(path)) {
	case "/", "/tmp", "/tmp/work":
		return true
	}
	return false
}

// privateTmpSafe splits binds into those an agent may get and the paths of
// those that would cover its private /tmp (CoversPrivateTmp).
func privateTmpSafe(binds []Bind) (kept []Bind, skipped []string) {
	for _, b := range binds {
		if CoversPrivateTmp(b.Path) {
			skipped = append(skipped, b.Path)
			continue
		}
		kept = append(kept, b)
	}
	return kept, skipped
}

// within reports whether path is dir or lies under it (both cleaned, absolute).
func within(path, dir string) bool {
	if dir == "" || path == "" {
		return false
	}
	p, d := filepath.Clean(path), filepath.Clean(dir)
	if runtime.GOOS == "windows" {
		p, d = strings.ToLower(p), strings.ToLower(d)
	}
	if p == d {
		return true
	}
	if !strings.HasSuffix(d, string(filepath.Separator)) {
		d += string(filepath.Separator)
	}
	return strings.HasPrefix(p, d)
}

// splitBinds orders an agent's binds around the hide-list: a bind outside every
// hidden path is mounted BEFORE the hides (so a hidden path inside it is still
// masked), a bind inside a hidden path AFTER them (it re-exposes that one
// subtree: the agent's code inside the kernel directory). Missing paths are
// dropped and named.
func splitBinds(binds []Bind, hide []string) (before, after []Bind, missing []string) {
	for _, b := range binds {
		if b.Path == "" {
			continue
		}
		if _, err := os.Stat(b.Path); err != nil {
			missing = append(missing, b.Path)
			continue
		}
		inside := false
		for _, h := range hide {
			if within(b.Path, h) {
				inside = true
				break
			}
		}
		if inside {
			after = append(after, b)
		} else {
			before = append(before, b)
		}
	}
	return before, after, missing
}
