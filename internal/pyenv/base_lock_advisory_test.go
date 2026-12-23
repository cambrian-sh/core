package pyenv

// CAMBR-DF236: the base lock pinned transformers 5.13.0, inside advisory
// GHSA-p9cj-vqc4-6qf6 (fixed in 5.25.0), and the core merge gate's dependency
// scan stopped every merge.

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// advisoryFloors are the first fixed versions of advisories the base lock once
// pinned inside. The merge gate's osv-scanner resolves the agents' direct-only
// requirements.txt itself, so security/vex.openvex.json states those findings
// not_affected only because the installed env, agents/base.lock, is past the
// fix. This is the offline floor that keeps the lock from moving back inside.
var advisoryFloors = []struct {
	pkg, fixed, advisory string
}{
	{"transformers", "5.25.0", "GHSA-p9cj-vqc4-6qf6"},
}

func TestReleaseBaseLockIsPastFixedAdvisories(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "agents", "base.lock"))
	if err != nil {
		t.Fatal(err)
	}
	lock, err := ParseLock(b)
	if err != nil {
		t.Fatalf("base lock: %v", err)
	}
	for _, f := range advisoryFloors {
		var pinned []string
		for _, r := range lock.Requirements {
			if NormalizeName(r.Name) == f.pkg {
				pinned = append(pinned, r.Version)
			}
		}
		if len(pinned) == 0 {
			t.Errorf("%s: not pinned in the base lock; drop its advisory floor or pin it", f.pkg)
		}
		for _, v := range pinned {
			if releaseLess(t, v, f.fixed) {
				t.Errorf("%s==%s is inside %s (fixed in %s)", f.pkg, v, f.advisory, f.fixed)
			}
		}
	}
}

// releaseLess compares plain MAJOR.MINOR.PATCH releases.
func releaseLess(t *testing.T, a, b string) bool {
	t.Helper()
	pa, pb := releaseParts(t, a), releaseParts(t, b)
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

func releaseParts(t *testing.T, v string) [3]int {
	t.Helper()
	var out [3]int
	parts := strings.SplitN(v, ".", 3)
	if len(parts) != 3 {
		t.Fatalf("version %q: want MAJOR.MINOR.PATCH", v)
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			t.Fatalf("version %q: want a plain release: %v", v, err)
		}
		out[i] = n
	}
	return out
}
