package pyrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cambrian-sh/core/domain"
)

// ArtifactToolName names the producer on an artifact's ledger entry.
const ArtifactToolName = "sandboxed_python_run"

// ExploratoryGrade is what every exploratory run's outputs carry (ADR-0164
// D6): agent-written code is never decision-grade.
const ExploratoryGrade = "own method — not decision-grade"

// validateArtifacts refuses a malformed artifact declaration before anything
// runs: names are relative slash paths inside the outputs folder (never
// outputs.json, never "..", unique), and artifacts need the computation record
// they come from (ADR-0164 D4: provenance = the computation record).
func validateArtifacts(decl []domain.SandboxedArtifactDecl, provenance string) error {
	if len(decl) == 0 {
		return nil
	}
	if strings.TrimSpace(provenance) == "" {
		return errors.New("artifacts are declared but no provenance (computation record) is given")
	}
	seen := map[string]bool{}
	for _, a := range decl {
		n := a.Name
		clean := path.Clean(n)
		if n == "" || clean != n || path.IsAbs(n) || strings.HasPrefix(n, "../") || n == ".." ||
			strings.Contains(n, `\`) || strings.Contains(n, ":") || n == OutputsFile {
			return fmt.Errorf("artifact name %q is not a relative path inside the outputs folder", n)
		}
		if seen[n] {
			return fmt.Errorf("artifact %q is declared twice", n)
		}
		seen[n] = true
	}
	return nil
}

// collectArtifacts checks every file the run left in its outputs folder
// besides outputs.json against the declaration — undeclared, not a regular
// file, over the size cap, or a required one missing: the run is failed —
// and only then records each as a run-ledger artifact entry (ADR-0164 D4,
// ADR-0157 D5.2): classified at write from the run's inputs (the staged
// ledger entries it was derived from and the kernel-written files'
// classifications), its provenance the computation record, never JSON.
func (r *Runner) collectArtifacts(ctx context.Context, req domain.SandboxedRunRequest, outDir string, sources []string) ([]domain.SandboxedArtifact, string) {
	want := make(map[string]domain.SandboxedArtifactDecl, len(req.Artifacts))
	for _, a := range req.Artifacts {
		want[a.Name] = a
	}
	type found struct {
		name, abs string
		size      int64
	}
	var files []found
	var problem string
	_ = filepath.WalkDir(outDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || problem != "" {
			return nil //nolint:nilerr // an unreadable entry is reported below as missing
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(outDir, p)
		if rerr != nil {
			return nil //nolint:nilerr
		}
		name := filepath.ToSlash(rel)
		if name == OutputsFile {
			return nil
		}
		_, ok := want[name]
		if !ok && !req.CollectOutputs {
			problem = fmt.Sprintf("%s: undeclared artifact %s", domain.SandboxedCauseArtifacts, name)
			return nil
		}
		if !d.Type().IsRegular() {
			problem = fmt.Sprintf("%s: %s is not a regular file", domain.SandboxedCauseArtifacts, name)
			return nil
		}
		info, ierr := os.Stat(p) // by path: a directory listing can report a stale size (NTFS)
		if ierr != nil {
			problem = fmt.Sprintf("%s: %s: %v", domain.SandboxedCauseArtifacts, name, ierr)
			return nil
		}
		if info.Size() > r.o.MaxArtifactBytes {
			problem = fmt.Sprintf("%s: %s is %d bytes, over the %d-byte artifact cap", domain.SandboxedCauseArtifacts,
				name, info.Size(), r.o.MaxArtifactBytes)
			return nil
		}
		files = append(files, found{name: name, abs: p, size: info.Size()})
		return nil
	})
	if problem != "" {
		return nil, problem
	}
	if req.CollectOutputs && len(files) > domain.MaxCollectedOutputs {
		return nil, fmt.Sprintf("%s: the run wrote %d output files, over the %d kept", domain.SandboxedCauseArtifacts,
			len(files), domain.MaxCollectedOutputs)
	}
	got := map[string]bool{}
	for _, f := range files {
		got[f.name] = true
	}
	for _, a := range req.Artifacts {
		if !a.Optional && !got[a.Name] {
			return nil, fmt.Sprintf("%s: the run did not write the declared artifact %s", domain.SandboxedCauseArtifacts, a.Name)
		}
	}
	if len(files) == 0 {
		return nil, ""
	}
	if r.o.Ledger == nil {
		return nil, domain.SandboxedCauseArtifacts + ": the run ledger is unavailable, so artifacts cannot be recorded"
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
	out := make([]domain.SandboxedArtifact, 0, len(files))
	for _, f := range files {
		body, err := os.ReadFile(f.abs)
		if err != nil {
			return out, fmt.Sprintf("%s: %s: %v", domain.SandboxedCauseArtifacts, f.name, err)
		}
		meta := map[string]string{"artifact": f.name, "computation": req.Provenance,
			"label": req.Label, "kind": string(req.Kind)}
		if req.Kind == domain.SandboxedRunExploratory {
			meta["grade"] = ExploratoryGrade
		}
		args, _ := json.Marshal(meta)
		ct := want[f.name].ContentType
		if ct == "" {
			ct = artifactContentType(f.name)
		}
		ent, err := r.o.Ledger.Record(ctx, domain.LedgerRecord{
			Kind: domain.LedgerArtifact, Provenance: domain.LedgerProvenanceFromContext(ctx),
			ToolName: ArtifactToolName, ArgsJSON: args, Writer: domain.SystemPrincipal,
			DerivedFrom: sources, SourceClassifications: req.InputClassifications,
			ContentType: ct, Body: body,
		})
		if err != nil {
			return out, fmt.Sprintf("%s: recording %s: %v", domain.SandboxedCauseArtifacts, f.name, err)
		}
		out = append(out, domain.SandboxedArtifact{Name: f.name, LedgerID: ent.ID, SizeBytes: f.size})
	}
	return out, ""
}

func artifactContentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".parquet":
		return "application/vnd.apache.parquet"
	case ".pkl", ".pickle", ".joblib":
		return "application/octet-stream"
	}
	if t := mime.TypeByExtension(path.Ext(name)); t != "" {
		return t
	}
	return "application/octet-stream"
}
