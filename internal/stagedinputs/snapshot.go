package stagedinputs

import (
	"context"
	"fmt"

	"github.com/cambrian-sh/core/domain"
)

// StageSnapshot stages a sandboxed Python run's inputs (ADR-0164 D4): files
// the kernel already read through an access fence (series and as-of reads, a
// dataset manifest) and run-ledger ids read here through the enforced ledger
// reader under ctx's predicate (forbidden = absent: the whole snapshot is
// refused). Both land in one fresh per-run folder under the same caps as a
// tool call's staged inputs (MaxFiles, MaxTotalBytes); anything over a cap,
// unreadable, or with a name that is not a plain file name refuses the whole
// snapshot and leaves nothing on disk. The caller deletes the folder with
// Cleanup after the run.
//
// The ADR-0165 rules of Stage hold here too (fromLedger): a platform-only entry
// is refused — the run is one an agent can parameterise — and a dataset part is
// linked, counted against MaxDatasetBytes instead of MaxTotalBytes.
//
// It is the second entry into the one staging pathway (the first is Stage, for
// a tool that declares staged_inputs): same folder layout, caps, ledger read
// and cleanup, no second stager.
func (s *Stager) StageSnapshot(ctx context.Context, files []domain.SandboxedRunFile, ledgerIDs []string) (domain.StagedCall, error) {
	return s.snapshot(ctx, files, ledgerIDs, nil)
}

// snapshot is StageSnapshot with the held-back ids a PlatformStager admits
// although they carry the platform-only mark (nil for every other caller: no
// entry is admitted then).
func (s *Stager) snapshot(ctx context.Context, files []domain.SandboxedRunFile, ledgerIDs, heldBack []string) (domain.StagedCall, error) {
	if n := len(files) + len(ledgerIDs) + len(heldBack); n > s.cfg.MaxFiles {
		return nil, fmt.Errorf("%d inputs requested; at most %d per run", n, s.cfg.MaxFiles)
	}
	var (
		items    []resolved
		total    int64
		datasets int64
	)
	names := map[string]bool{}
	add := func(r resolved) error {
		if r.link != "" {
			datasets += r.size
			if datasets > s.cfg.MaxDatasetBytes {
				return fmt.Errorf("dataset parts exceed %d bytes (execution.datasets.max_staged_bytes)", s.cfg.MaxDatasetBytes)
			}
			items = append(items, r)
			return nil
		}
		total += int64(len(r.data))
		if total > s.cfg.MaxTotalBytes {
			return fmt.Errorf("inputs exceed %d bytes", s.cfg.MaxTotalBytes)
		}
		items = append(items, r)
		return nil
	}
	for _, f := range files {
		if f.Name == "" || safeName(f.Name) != f.Name || f.Name == "." || f.Name == ".." {
			return nil, fmt.Errorf("input file name %q is not a plain file name", f.Name)
		}
		if names[f.Name] {
			return nil, fmt.Errorf("input file name %q appears twice", f.Name)
		}
		names[f.Name] = true
		if err := add(resolved{ref: f.Name, name: f.Name, data: f.Data}); err != nil {
			return nil, err
		}
	}
	seen := map[string]bool{}
	stage := func(id string, admitPlatformOnly bool) error {
		if seen[id] {
			return nil
		}
		seen[id] = true
		if !domain.IsLedgerID(id) {
			return fmt.Errorf("%q is not a run-ledger id", id)
		}
		r, err := s.fromLedger(ctx, id, admitPlatformOnly)
		if err != nil {
			return err
		}
		return add(r)
	}
	// Held-back ids first: an id named both as held back and as an ordinary
	// input must not be admitted through the ordinary list, so a repeat in
	// ledgerIDs is refused below instead of skipped.
	held := map[string]bool{}
	for _, id := range heldBack {
		held[id] = true
		if err := stage(id, true); err != nil {
			return nil, err
		}
	}
	for _, id := range ledgerIDs {
		if held[id] {
			return nil, fmt.Errorf("%s: named both as held-back data and as an ordinary input", id)
		}
		if err := stage(id, false); err != nil {
			return nil, err
		}
	}
	return s.write(ctx, items, total)
}

// InputsDir is a staged call's inputs folder on the host (for a launcher that
// shows it read-only to a sandboxed process), "" for a call this package did
// not make.
func InputsDir(c domain.StagedCall) string {
	if cc, ok := c.(*call); ok {
		return cc.inputs
	}
	return ""
}

// Files maps each staged input (a file name, or a ledger id as requested) to
// its file name inside the inputs folder; nil for a call this package did not
// make.
func Files(c domain.StagedCall) map[string]string {
	cc, ok := c.(*call)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(cc.files))
	for k, v := range cc.files {
		out[k] = v
	}
	return out
}
