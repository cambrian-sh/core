package agentmgr

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// ADR-0145 D10 under the ADR-0157 sandbox (ENG-3497). A sandboxed agent cannot
// see the kernel's run-trace directory: the sandbox grants it no bind there, and
// granting one would let files leave an agent without the kernel (D5.1). So a
// sandboxed instance traces into its own scratch — CAMBRIAN_TRACE_DIR points at
// <scratch>/trace when the run trace is on — and when the instance exits the
// kernel copies the trace files it finds there into the run-trace directory,
// under names it chooses, before the scratch is removed. Agent traces therefore
// appear when the instance exits, not while it runs.
//
// Rejected: a writable bind on the trace directory, or a private per-instance
// directory under it. Either widens what an agent may write outside its scratch.

// AgentTraceEnv is the SDK's run-trace directory variable
// (sdk cambrian_agent_sdk/run_trace.py ENV_DIR).
const AgentTraceEnv = "CAMBRIAN_TRACE_DIR"

// AgentTraceDir is the trace folder's path relative to the instance scratch.
const AgentTraceDir = "trace"

// traceFileExt is the one kind of file collected: the SDK's JSONL span files.
const traceFileExt = ".jsonl"

// collectTraces copies the regular *.jsonl files at the top of an exited
// instance's scratch trace/ folder into the kernel's run-trace directory. Links
// and anything not a regular file are skipped (a link could point outside the
// scratch); an existing file in the trace directory is never overwritten. It
// returns how many files were copied; problems are logged, never fatal — the
// trace is diagnostics, and the instance's teardown must go on.
func (s *AgentSandbox) collectTraces(agentID, instanceID, workdir string) int {
	if s == nil || s.traceDir == "" || workdir == "" {
		return 0
	}
	n, err := copyTraceFiles(filepath.Join(workdir, AgentTraceDir), s.traceDir, agentID, instanceID)
	if err != nil {
		slog.Warn("run trace: agent trace files not all collected", "agent", agentID, "instance", instanceID,
			"copied", n, "err", err)
	}
	return n
}

// copyTraceFiles is collectTraces' file work: src is the scratch trace folder,
// dst the kernel's run-trace directory.
func copyTraceFiles(src, dst, agentID, instanceID string) (int, error) {
	entries, err := os.ReadDir(src)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	var (
		copied   int
		problems []string
	)
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(strings.ToLower(e.Name()), traceFileExt) {
			continue // directories, links, devices, other files: not traces
		}
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return copied, err
		}
		name := traceFileName(agentID, instanceID, e.Name())
		if err := copyRegularFile(filepath.Join(src, e.Name()), filepath.Join(dst, name)); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", e.Name(), err))
			continue
		}
		copied++
	}
	if len(problems) > 0 {
		return copied, errors.New(strings.Join(problems, "; "))
	}
	return copied, nil
}

// traceFileName is the kernel's name for one collected trace file: it starts
// with "agent-" (how trace readers tell agent files from the kernel's), names
// the agent and the instance — kernel facts — and keeps the agent's own file
// name, sanitised, only as a suffix.
func traceFileName(agentID, instanceID, base string) string {
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	stem = strings.TrimPrefix(stem, "agent-")
	return "agent-" + safeName(agentID) + "-" + shortInstance(instanceID) + "-" + safeName(stem) + traceFileExt
}

func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		return "trace"
	}
	if len(out) > 120 {
		out = out[:120]
	}
	return out
}

// copyRegularFile copies src to a new file dst. src must still be the regular
// file it was listed as when it is opened (no link swapped in), and dst must
// not exist.
func copyRegularFile(src, dst string) error {
	before, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(before, opened) {
		return errors.New("file changed while it was opened")
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}
