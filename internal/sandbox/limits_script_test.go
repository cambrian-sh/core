package sandbox

import (
	"strings"
	"testing"
)

// ENG-2279: the task ceiling is set in a form every POSIX /bin/sh accepts —
// -u (bash, busybox, macOS sh), else -p (dash, Debian/Ubuntu's /bin/sh) —
// and a shell that takes neither refuses the launch instead of starting the
// agent without it.
func TestLimitScript_TaskCeilingIsPortableAndFailsClosed(t *testing.T) {
	got := limitScript(TierPolicy{MemoryMB: 512, CPUTimeSec: 30, MaxTasks: 64}, true)
	want := `ulimit -d 524288; ulimit -t 31; ulimit -S -t 30; ` +
		`{ ulimit -u 64 2>/dev/null || ulimit -p 64 2>/dev/null; } || { echo '` + taskCeilingRefusal + `' >&2; exit 126; }; ` +
		`exec "$@"`
	if got != want {
		t.Fatalf("script:\n got %s\nwant %s", got, want)
	}
	if strings.Contains(got, "ulimit -u 64;") {
		t.Fatal("a bare `ulimit -u` is back: dash rejects it and the script runs on without the ceiling")
	}
}

// The ceiling falls back to MaxProcesses, and is left out outside a fresh
// user namespace (RLIMIT_NPROC would count every process of the uid there).
func TestLimitScript_CeilingOnlyInsideAUserNamespace(t *testing.T) {
	if got := limitScript(TierPolicy{MaxProcesses: 8}, true); !strings.Contains(got, "ulimit -u 8 ") || !strings.Contains(got, "ulimit -p 8 ") {
		t.Fatalf("MaxProcesses fallback missing: %s", got)
	}
	if got := limitScript(TierPolicy{MemoryMB: 1, MaxTasks: 8}, false); strings.Contains(got, "ulimit -u") || strings.Contains(got, "ulimit -p") {
		t.Fatalf("task ceiling emitted outside a user namespace: %s", got)
	}
	if got := limitScript(TierPolicy{}, true); got != `exec "$@"` {
		t.Fatalf("no limits: %s", got)
	}
}
