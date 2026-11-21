package config

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// MethodsConfig is execution.methods: the one sandboxed Python run every
// analysis runs through — decision-grade methods and agents' exploratory code
// (ADR-0164 D4, ENG-2358). Read by the composition root (app.newSandboxedPythonRun)
// into internal/pyrun. The containment itself is not configurable: every run
// is offline, write-confined, with the kernel's state hidden, and refused on a
// host that cannot enforce that; what is configured here are the limits. 0 in
// any field uses its default (DefaultConfig).
type MethodsConfig struct {
	// CPUTimeSec is a run's CPU-time limit in seconds. Default 300.
	CPUTimeSec int `json:"cpu_time_sec"`
	// WallClockSec is a run's wall-clock limit in seconds. Default 600.
	WallClockSec int `json:"wall_clock_sec"`
	// MemoryMB is a run's memory limit in MiB. Default 2048.
	MemoryMB int `json:"memory_mb"`
	// MaxProcesses bounds a run's process tree (fork bombs). Default 8.
	MaxProcesses int `json:"max_processes"`
	// MaxTasks is the Linux task ceiling (threads count). Default 64.
	MaxTasks int `json:"max_tasks"`
	// ScratchMB is a run's working-directory quota in MiB. Default 1024.
	ScratchMB int `json:"scratch_mb"`
	// MaxConcurrent is how many runs may run at once on this host, so the
	// per-run memory limits hold together. Default 2.
	MaxConcurrent int `json:"max_concurrent"`
	// MaxQueued is how many more may wait for a slot; beyond that a run is
	// refused (queue_full). Default 64.
	MaxQueued int `json:"max_queued"`
	// MaxInputFiles / MaxInputBytes cap one run's staged input snapshot.
	// Defaults 32 and 256 MiB.
	MaxInputFiles int   `json:"max_input_files"`
	MaxInputBytes int64 `json:"max_input_bytes"`
	// MaxOutputBytes caps a run's outputs.json. Default 8 MiB.
	MaxOutputBytes int64 `json:"max_output_bytes"`
	// MaxArtifactBytes caps one declared artifact output (ADR-0164 D4: fitted
	// pipelines, model files, Parquet parts of at most 100 MiB). Default 100 MiB.
	MaxArtifactBytes int64 `json:"max_artifact_bytes"`
	// WorkerBatchWallClockSec is a long-running worker's per-batch wall-clock
	// limit in seconds (ADR-0164 D4 revision 3). Default 60.
	WorkerBatchWallClockSec int `json:"worker_batch_wall_clock_sec"`
	// WorkerIdleSec stops a long-running worker that served no batch for this
	// long, giving its concurrency slot back. Default 600.
	WorkerIdleSec int `json:"worker_idle_sec"`
	// WorkRoot holds every run's working directory and staged inputs; "" ⇒
	// <user cache>/cambrian/methods. Hidden from every run but its own folders.
	WorkRoot string `json:"work_root,omitempty"`
	// ModulePaths are read-only folders of Python packages every run can import:
	// each absolute folder is shown read-only to the run and appended to its
	// sys.path after the managed environment's own packages (ENG-2586, owner
	// decision 2026-11-21). Plugins add theirs at Register
	// (app.Registry.AddSandboxModulePath); these come first. The containment does
	// not change: no network, no writes outside the run's folder.
	ModulePaths []string `json:"module_paths,omitempty"`
}

// WithDefaults returns m with every 0 replaced by its default and WorkRoot
// resolved.
func (m MethodsConfig) WithDefaults() MethodsConfig {
	d := DefaultConfig().Execution.Methods
	if m.CPUTimeSec == 0 {
		m.CPUTimeSec = d.CPUTimeSec
	}
	if m.WallClockSec == 0 {
		m.WallClockSec = d.WallClockSec
	}
	if m.MemoryMB == 0 {
		m.MemoryMB = d.MemoryMB
	}
	if m.MaxProcesses == 0 {
		m.MaxProcesses = d.MaxProcesses
	}
	if m.MaxTasks == 0 {
		m.MaxTasks = d.MaxTasks
	}
	if m.ScratchMB == 0 {
		m.ScratchMB = d.ScratchMB
	}
	if m.MaxConcurrent == 0 {
		m.MaxConcurrent = d.MaxConcurrent
	}
	if m.MaxQueued == 0 {
		m.MaxQueued = d.MaxQueued
	}
	if m.MaxInputFiles == 0 {
		m.MaxInputFiles = d.MaxInputFiles
	}
	if m.MaxInputBytes == 0 {
		m.MaxInputBytes = d.MaxInputBytes
	}
	if m.MaxOutputBytes == 0 {
		m.MaxOutputBytes = d.MaxOutputBytes
	}
	if m.MaxArtifactBytes == 0 {
		m.MaxArtifactBytes = d.MaxArtifactBytes
	}
	if m.WorkerBatchWallClockSec == 0 {
		m.WorkerBatchWallClockSec = d.WorkerBatchWallClockSec
	}
	if m.WorkerIdleSec == 0 {
		m.WorkerIdleSec = d.WorkerIdleSec
	}
	if m.WorkRoot == "" {
		m.WorkRoot = defaultMethodsWorkRoot()
	}
	return m
}

// CPUTime / WallClock are the limits as durations (defaults applied by the caller).
func (m MethodsConfig) CPUTime() time.Duration   { return time.Duration(m.CPUTimeSec) * time.Second }
func (m MethodsConfig) WallClock() time.Duration { return time.Duration(m.WallClockSec) * time.Second }

// WorkerBatchWallClock / WorkerIdle are the long-running worker's limits as
// durations (defaults applied by the caller).
func (m MethodsConfig) WorkerBatchWallClock() time.Duration {
	return time.Duration(m.WorkerBatchWallClockSec) * time.Second
}
func (m MethodsConfig) WorkerIdle() time.Duration {
	return time.Duration(m.WorkerIdleSec) * time.Second
}

func defaultMethodsWorkRoot() string {
	if d, err := os.UserCacheDir(); err == nil && d != "" {
		return filepath.Join(d, "cambrian", "methods")
	}
	return filepath.Join(os.TempDir(), "cambrian-methods")
}

// validate refuses negative bounds (0 uses the default).
func (m MethodsConfig) validate() string {
	if m.CPUTimeSec < 0 || m.WallClockSec < 0 || m.MemoryMB < 0 || m.MaxProcesses < 0 || m.MaxTasks < 0 ||
		m.ScratchMB < 0 || m.MaxConcurrent < 0 || m.MaxQueued < 0 || m.MaxInputFiles < 0 || m.MaxInputBytes < 0 ||
		m.MaxOutputBytes < 0 || m.MaxArtifactBytes < 0 || m.WorkerBatchWallClockSec < 0 || m.WorkerIdleSec < 0 {
		return "methods: every limit must be >= 0 (0 uses the default)"
	}
	for _, p := range m.ModulePaths {
		if !filepath.IsAbs(p) {
			return fmt.Sprintf("methods: module_paths entry %q must be an absolute folder", p)
		}
	}
	if m.MaxConcurrent > 256 {
		return fmt.Sprintf("methods: max_concurrent %d is over 256", m.MaxConcurrent)
	}
	return ""
}
