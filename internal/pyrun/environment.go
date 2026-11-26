package pyrun

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/pyenv"
)

// blasProbe is kernel code run once per base generation at
// the methods tier: it reports the BLAS the numeric stack loads and the CPU
// kernel OpenBLAS selected on this host (threadpoolctl, in the base lock with
// scikit-learn), falling back to numpy's build configuration. The selected
// kernel matters: OpenBLAS dispatches per CPU, so two hosts on one release
// lock can differ in the last digits (ADR-0164 D5).
const blasProbe = `import json, os
import numpy
blas = ""
try:
    import threadpoolctl
    pools = [p for p in threadpoolctl.threadpool_info() if p.get("user_api") == "blas"]
    blas = "; ".join(sorted("%s %s %s" % (p.get("internal_api"), p.get("version"), p.get("architecture")) for p in pools))
except Exception:
    blas = ""
if not blas:
    dep = numpy.show_config(mode="dicts").get("Build Dependencies", {}).get("blas", {})
    blas = "%s %s (build)" % (dep.get("name", "unknown"), dep.get("version", "unknown"))
with open(os.path.join(os.environ["CAMBRIAN_OUTPUTS"], "outputs.json"), "w", encoding="utf-8") as f:
    json.dump({"blas": blas}, f)
`

// Environment implements domain.SandboxedPythonRun: the current base
// generation's marker (digest, release-lock hash, platform) and the BLAS
// probe's answer, probed once per generation through a contained run.
func (r *Runner) Environment(ctx context.Context) (domain.SandboxedEnvironment, error) {
	interp, err := r.o.Python.Interpreter()
	if err != nil {
		return domain.SandboxedEnvironment{}, fmt.Errorf("%w: %s: %v", domain.ErrSandboxedRunRefused, domain.SandboxedCauseUnavailable, err)
	}
	m, err := pyenv.ReadMarker(interp.Home)
	if err != nil {
		return domain.SandboxedEnvironment{}, fmt.Errorf("%w: %s: %v", domain.ErrSandboxedRunRefused, domain.SandboxedCauseUnavailable, err)
	}
	// One probe per generation: concurrent first callers wait for it rather
	// than each launching their own.
	r.envMu.Lock()
	defer r.envMu.Unlock()
	blas, ok := r.blas[m.ID]
	if !ok {
		res, err := r.Run(ctx, domain.SandboxedRunRequest{
			Kind: domain.SandboxedRunMethod, Label: "environment:blas-probe", Script: blasProbe,
			Outputs: []domain.SandboxedOutputField{{Name: "blas", Type: domain.SandboxedOutputString}},
		})
		if err != nil {
			return domain.SandboxedEnvironment{}, fmt.Errorf("BLAS probe: %w", err)
		}
		if err := json.Unmarshal(res.Outputs["blas"], &blas); err != nil || strings.TrimSpace(blas) == "" {
			return domain.SandboxedEnvironment{}, fmt.Errorf("%w: %s: the BLAS probe returned no BLAS", domain.ErrSandboxedRunFailed, domain.SandboxedCauseSchema)
		}
		if r.blas == nil {
			r.blas = map[string]string{}
		}
		r.blas[m.ID] = blas
	}
	return domain.SandboxedEnvironment{Generation: m.ID, ReleaseLock: m.Inputs.LockSHA256, Platform: m.Inputs.Platform, BLAS: blas,
		DevelopmentOnly: developmentOnly(r.o.ReleaseLockSHA256, m.Inputs.LockSHA256)}, nil
}

// developmentOnly reports an environment installed from a lock other than
// the release lock (ADR-0175 D12).
func developmentOnly(release, installed string) bool {
	return release != "" && !strings.EqualFold(release, installed)
}
