//go:build linux

package sandbox

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// maxProcesses reads the "Max processes" soft and hard limits from a
// /proc/<pid>/limits text.
func maxProcesses(t *testing.T, limits string) (soft, hard string) {
	t.Helper()
	for _, line := range strings.Split(limits, "\n") {
		if rest, ok := strings.CutPrefix(line, "Max processes"); ok {
			f := strings.Fields(rest)
			if len(f) >= 2 {
				return f[0], f[1]
			}
		}
	}
	t.Fatalf("no Max processes line in:\n%s", limits)
	return "", ""
}

// ceilingFor picks a task ceiling the test user may set: at most the hard
// limit (lowering needs no privilege; raising does).
func ceilingFor(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile("/proc/self/limits")
	if err != nil {
		t.Skip("no /proc/self/limits: " + err.Error())
	}
	_, hard := maxProcesses(t, string(b))
	n := 4096
	if h, err := strconv.Atoi(hard); err == nil && h < n {
		n = h
	}
	return n
}

// shells are the /bin/sh implementations present here: dash (Debian/Ubuntu),
// bash, busybox ash. Each must apply the ceiling the script sets.
func shells(t *testing.T) [][]string {
	var out [][]string
	seen := map[string]bool{}
	for _, c := range [][]string{{"/bin/sh"}, {"dash"}, {"bash"}, {"busybox", "sh"}} {
		p, err := exec.LookPath(c[0])
		if err != nil {
			continue
		}
		if r, err := os.Readlink(p); err == nil && len(c) == 1 {
			if seen[r] {
				continue
			}
			seen[r] = true
		}
		out = append(out, append([]string{p}, c[1:]...))
	}
	if len(out) == 0 {
		t.Skip("no POSIX shell found")
	}
	return out
}

// ENG-2279: under every shell found here — dash included, whose ulimit has no
// -u — the launch script leaves the exec'd process with RLIMIT_NPROC at the
// tier's ceiling.
func TestLinuxLimitScript_EveryShellAppliesTheTaskCeiling(t *testing.T) {
	n := ceilingFor(t)
	script := limitScript(TierPolicy{MaxTasks: n}, true)
	for _, sh := range shells(t) {
		args := append(append(sh[1:], "-c", script, "sh"), "cat", "/proc/self/limits")
		out, err := exec.Command(sh[0], args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", sh, err, out)
		}
		if soft, _ := maxProcesses(t, string(out)); soft != strconv.Itoa(n) {
			t.Fatalf("%v: RLIMIT_NPROC soft = %s, want %d\n%s", sh, soft, n, out)
		}
	}
}

// A shell whose ulimit takes neither -u nor -p refuses the launch: exit 126,
// the reason on stderr, and the server never runs.
func TestLinuxLimitScript_NoCeilingNoLaunch(t *testing.T) {
	script := "ulimit() { return 2; }; " + limitScript(TierPolicy{MaxTasks: 8}, true)
	for _, sh := range shells(t) {
		args := append(append(sh[1:], "-c", script, "sh"), "echo", "server-ran")
		out, err := exec.Command(sh[0], args...).CombinedOutput()
		ee, ok := err.(*exec.ExitError)
		if !ok || ee.ExitCode() != 126 || strings.Contains(string(out), "server-ran") || !strings.Contains(string(out), taskCeilingRefusal) {
			t.Fatalf("%v: err %v, output %q; want exit 126 with the refusal and no server", sh, err, out)
		}
	}
}

// Through the real launch path (Start → bubblewrap → sh wrapper): an
// unprivileged bwrap launch runs the server with RLIMIT_NPROC at the tier's
// task ceiling. Needs usable bubblewrap and a non-root user (the user
// namespace the ceiling is scoped to); elsewhere it skips.
func TestLinuxBubblewrapLaunchAppliesTheTaskCeiling(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as root: the ceiling applies only when the launch drops to nobody (low_privilege)")
	}
	p := testPolicy(t)
	if bw, why := bwrapUsable(p.BwrapPath); bw == "" {
		t.Skip("bubblewrap not usable here: " + why)
	}
	n := ceilingFor(t)
	tp := p.Tiers[TierFirstParty]
	tp.ConfineFS, tp.DenyNetwork, tp.MaxTasks = true, true, n
	p.Tiers[TierFirstParty] = tp
	spec := p.Resolve("nproc", "first-party", "", false, ServerSpec{})
	c := fixture(t, "limits")
	c.Path = copyInto(t, c.Path, WorkdirFor(p, spec))
	proc, rep, err := Start(context.Background(), spec, c)
	if err != nil {
		t.Fatalf("start: %v (%+v)", err, rep)
	}
	defer func() { _ = proc.Close() }()
	line, err := bufio.NewReader(proc).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(line), "nproc="+strconv.Itoa(n); got != want {
		t.Fatalf("the launched server's RLIMIT_NPROC: %q, want %q (%s)", got, want, rep.Summary())
	}
}
