package sandbox

import (
	"strconv"
	"strings"
)

// limitScript is the `/bin/sh -c` script every Unix native launch starts
// through (start_unix.go): the per-process limits, then `exec "$@"`, so the
// limits are in place before the server's first instruction.
//
// The memory and CPU limits are best effort per statement (`; `), as they
// always were: -d and -t mean the same in every POSIX shell. The task ceiling
// is not (ENG-2279). /bin/sh is dash on Debian and Ubuntu, and dash's ulimit
// has no -u: it names RLIMIT_NPROC -p ("Illegal option -u", exit 2, and the
// script went on). bash, busybox and macOS sh name it -u, and bash's -p is the
// read-only pipe size, so -u is tried first and -p only when -u is refused. A
// shell that takes neither refuses the launch (exit 126) rather than start the
// agent without the ceiling: the polling limit watch alone (limits_watch.go)
// cannot stop a fork burst between two polls.
//
// No ulimit -u/-p is emitted when taskCeiling is false: outside a fresh user
// namespace RLIMIT_NPROC counts every process of the uid, not the sandbox's.
func limitScript(tp TierPolicy, taskCeiling bool) string {
	var lim []string
	if tp.MemoryMB > 0 {
		lim = append(lim, "ulimit -d "+strconv.Itoa(tp.MemoryMB*1024))
	}
	if tp.CPUTimeSec > 0 {
		// The soft limit is the CPU-time limit and the hard limit one second
		// above it. At the soft limit Linux sends SIGXCPU, which ends the
		// process and names the cause; a process that catches it is killed at
		// the hard limit. Equal limits send only SIGKILL, which bubblewrap
		// reports as a bare exit 137 (CAMBR-DF186). Both limits first, then
		// the soft one lowered: no shell must set a hard limit below the soft.
		lim = append(lim, "ulimit -t "+strconv.Itoa(tp.CPUTimeSec+1)+"; ulimit -S -t "+strconv.Itoa(tp.CPUTimeSec))
	}
	if n := tp.taskCeiling(); n > 0 && taskCeiling {
		lim = append(lim, taskCeilingStatement(n))
	}
	return strings.Join(append(lim, `exec "$@"`), "; ")
}

// taskCeilingRefusal is what a shell that can set no task ceiling prints
// before refusing the launch.
const taskCeilingRefusal = "cambrian sandbox: this shell cannot set the task ceiling (ulimit -u or -p); refusing to start"

// taskCeilingStatement sets RLIMIT_NPROC to n in any POSIX shell, or exits 126.
func taskCeilingStatement(n int) string {
	s := strconv.Itoa(n)
	return "{ ulimit -u " + s + " 2>/dev/null || ulimit -p " + s + " 2>/dev/null; } || { echo '" +
		taskCeilingRefusal + "' >&2; exit 126; }"
}
