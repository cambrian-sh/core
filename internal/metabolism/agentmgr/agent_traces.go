package agentmgr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ADR-0145 D10 under the ADR-0157 sandbox (ENG-3497, ENG-3500). A sandboxed
// agent cannot see the kernel's run-trace directory: the sandbox grants it no
// bind there, and granting one would let files leave an agent without the
// kernel (D5.1). So a sandboxed instance traces into its own scratch —
// CAMBRIAN_TRACE_DIR points at <scratch>/trace when the run trace is on — and
// the kernel copies what it writes there into the run-trace directory, under
// names it chooses:
//   - while the instance runs, every execution.trace.agent_copy_interval_ms,
//     the complete new lines of each trace file (traceCopier.Start), so a live
//     watch of the trace directory sees agent calls within seconds;
//   - when it exits, before the scratch is removed, whatever is left, a last
//     unfinished line included (collectTraces).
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

// DefaultTraceCopyInterval is how often a running instance's new trace lines
// are copied when the sandbox is given no interval.
const DefaultTraceCopyInterval = 2 * time.Second

// traceCopyChunk bounds what one copy reads of one file at once.
const traceCopyChunk = 4 << 20

// traceCopier copies sandboxed instances' scratch trace files into the
// kernel's run-trace directory. One per AgentSandbox; its loop (Start) is the
// only background goroutine, and the exit copy runs on the instance's own
// cleanup.
type traceCopier struct {
	dst      string
	interval time.Duration

	mu   sync.Mutex
	live map[string]*traceSource // instance id → its trace folder

	stopOnce sync.Once
	stop     chan struct{}
}

// traceSource is one instance's scratch trace folder and how far each of its
// files has been copied.
type traceSource struct {
	agentID, instanceID, dir string

	mu     sync.Mutex
	done   bool
	copied map[string]int64 // scratch file name → bytes copied
	broken map[string]bool  // files that cannot be copied (name taken, swapped)
}

func newTraceCopier(dst string, interval time.Duration) *traceCopier {
	if interval <= 0 {
		interval = DefaultTraceCopyInterval
	}
	return &traceCopier{dst: dst, interval: interval, live: map[string]*traceSource{}, stop: make(chan struct{})}
}

// Start copies the running instances' new trace lines every interval until ctx
// ends or Stop is called. It blocks; the caller owns the goroutine.
func (c *traceCopier) Start(ctx context.Context) error {
	if c == nil {
		return nil
	}
	t := time.NewTicker(c.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-c.stop:
			return nil
		case <-t.C:
			c.copyLive()
		}
	}
}

// Stop ends Start. Safe to call more than once, and without Start.
func (c *traceCopier) Stop() {
	if c == nil {
		return
	}
	c.stopOnce.Do(func() { close(c.stop) })
}

// watch registers a launched instance's scratch trace folder.
func (c *traceCopier) watch(agentID, instanceID, workdir string) {
	if c == nil || workdir == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.live[instanceID] = newTraceSource(agentID, instanceID, filepath.Join(workdir, AgentTraceDir))
}

func newTraceSource(agentID, instanceID, dir string) *traceSource {
	return &traceSource{agentID: agentID, instanceID: instanceID, dir: dir, copied: map[string]int64{}, broken: map[string]bool{}}
}

// copyLive copies the complete new lines of every running instance's files.
func (c *traceCopier) copyLive() {
	c.mu.Lock()
	srcs := make([]*traceSource, 0, len(c.live))
	for _, s := range c.live {
		srcs = append(srcs, s)
	}
	c.mu.Unlock()
	for _, s := range srcs {
		if _, err := s.sync(c.dst, false); err != nil {
			slog.Warn("run trace: agent trace lines not copied", "agent", s.agentID, "instance", s.instanceID, "err", err)
		}
	}
}

// finish copies what is left of an exited instance's trace files and forgets
// it. An instance it never watched is copied from the start.
func (c *traceCopier) finish(agentID, instanceID, workdir string) (int, error) {
	c.mu.Lock()
	s, ok := c.live[instanceID]
	delete(c.live, instanceID)
	c.mu.Unlock()
	if !ok {
		s = newTraceSource(agentID, instanceID, filepath.Join(workdir, AgentTraceDir))
	}
	return s.sync(c.dst, true)
}

// sync appends each regular top-level *.jsonl file's new bytes to its
// kernel-named file in dst: only complete lines while the instance runs, all
// of it at exit (final). It returns how many files got bytes.
func (s *traceSource) sync(dst string, final bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return 0, nil
	}
	if final {
		s.done = true
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var (
		touched  int
		problems []string
	)
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasSuffix(strings.ToLower(name), traceFileExt) || s.broken[name] {
			continue // directories, links, devices, other files: not traces
		}
		n, err := s.copyFile(dst, name, final)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		if n > 0 {
			touched++
		}
	}
	if len(problems) > 0 {
		return touched, errors.New(strings.Join(problems, "; "))
	}
	return touched, nil
}

// copyFile appends one file's new bytes. src must still be the regular file
// it was listed as when it is opened (no link swapped in); the destination is
// created exclusively the first time, so a file already there is never
// written into.
func (s *traceSource) copyFile(dst, name string, final bool) (int64, error) {
	path := filepath.Join(s.dir, name)
	before, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	if !before.Mode().IsRegular() {
		s.broken[name] = true
		return 0, errors.New("not a regular file")
	}
	off := s.copied[name]
	size := before.Size()
	if size < off {
		// The SDK only appends; a shorter file was rewritten. What was
		// copied stays; copy on from the new end.
		s.copied[name] = size
		return 0, fmt.Errorf("the file shrank from %d to %d bytes", off, size)
	}
	if size == off {
		return 0, nil
	}
	in, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil {
		return 0, err
	}
	if !os.SameFile(before, opened) {
		s.broken[name] = true
		return 0, errors.New("the file changed while it was opened")
	}
	if _, err := in.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	var written int64
	for off < size {
		n := min(size-off, traceCopyChunk)
		buf := make([]byte, n)
		if _, err := io.ReadFull(in, buf); err != nil {
			return written, err
		}
		take := buf
		if !final {
			// A running agent may be mid-line: copy up to the last newline,
			// unless a whole chunk has none (a giant line is copied anyway).
			if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
				take = buf[:i+1]
			} else if n < traceCopyChunk {
				break
			}
		}
		if err := s.appendTo(dst, name, take); err != nil {
			return written, err
		}
		off += int64(len(take))
		written += int64(len(take))
		s.copied[name] = off
		if len(take) < len(buf) {
			break
		}
	}
	return written, nil
}

// appendTo appends b to the kernel's file for the scratch file name.
func (s *traceSource) appendTo(dst, name string, b []byte) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	target := filepath.Join(dst, traceFileName(s.agentID, s.instanceID, name))
	flags := os.O_WRONLY | os.O_APPEND
	if _, started := s.copied[name]; !started {
		flags |= os.O_CREATE | os.O_EXCL
	}
	out, err := os.OpenFile(target, flags, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			s.broken[name] = true
		}
		return err
	}
	if _, err := out.Write(b); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// collectTraces is the exit copy: what is left of an exited instance's scratch
// trace files goes to the run-trace directory before the scratch is removed.
// Problems are logged, never fatal — the trace is diagnostics, and the
// instance's teardown must go on.
func (s *AgentSandbox) collectTraces(agentID, instanceID, workdir string) int {
	if s == nil || s.traces == nil || workdir == "" {
		return 0
	}
	n, err := s.traces.finish(agentID, instanceID, workdir)
	if err != nil {
		slog.Warn("run trace: agent trace files not all collected", "agent", agentID, "instance", instanceID,
			"copied", n, "err", err)
	}
	return n
}

// watchTraces registers a launched instance's scratch trace folder with the
// live copy (no-op when the run trace is off).
func (s *AgentSandbox) watchTraces(agentID, instanceID, workdir string) {
	if s == nil || s.traces == nil {
		return
	}
	s.traces.watch(agentID, instanceID, workdir)
}

// RunTraceCopy copies running sandboxed instances' new trace lines into the
// run-trace directory until ctx ends or StopTraceCopy (ENG-3500). It blocks;
// the composition root runs it with the metabolism stack's workers. Without
// the run trace it returns at once.
func (s *AgentSandbox) RunTraceCopy(ctx context.Context) error {
	if s == nil || s.traces == nil {
		return nil
	}
	return s.traces.Start(ctx)
}

// StopTraceCopy ends RunTraceCopy.
func (s *AgentSandbox) StopTraceCopy() {
	if s == nil || s.traces == nil {
		return
	}
	s.traces.Stop()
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
