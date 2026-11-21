package stagedinputs_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/authz"
	"github.com/cambrian-sh/core/internal/stagedinputs"
)

// StageSnapshot (ADR-0164 D4, ENG-2358): a sandboxed run's snapshot holds
// exactly the kernel-written files and the ledger entries the caller may read;
// anything over a cap, forbidden, or with a path for a name refuses the whole
// snapshot and leaves nothing on disk; Cleanup removes the folder.
func TestStageSnapshot_ExactInputsCapsAndScope(t *testing.T) {
	led := &memLedger{rows: map[string]domain.LedgerEntry{
		"led_bank": {ID: "led_bank", Kind: domain.LedgerToolResult, Tags: []string{"finance"},
			Args: json.RawMessage(`{"path":"/data/bank.csv"}`), Body: content("date,amount\n")},
		"led_secret": {ID: "led_secret", Kind: domain.LedgerToolResult, Tags: []string{"secret"}, Body: content("x")},
	}}
	root := t.TempDir()
	st := stagedinputs.New(stagedinputs.Config{Root: root, MaxFiles: 3, MaxTotalBytes: 64}, authz.NewEnforcingLedger(led, nil))
	ctx := domain.WithScope(context.Background(), &domain.TagPredicate{ForbiddenTags: []string{"secret"}})

	call, err := st.StageSnapshot(ctx, []domain.SandboxedRunFile{{Name: "series.csv", Data: []byte("t,v\n1,2\n")}}, []string{"led_bank"})
	if err != nil {
		t.Fatal(err)
	}
	dir := stagedinputs.InputsDir(call)
	ents, _ := os.ReadDir(dir)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "bank.csv,series.csv" {
		t.Fatalf("staged %v", names)
	}
	if f := stagedinputs.Files(call); f["led_bank"] != "bank.csv" || f["series.csv"] != "series.csv" {
		t.Fatalf("files map %v", f)
	}
	if !strings.Contains(call.Sources()[0], "led_bank") {
		t.Fatalf("sources %v", call.Sources())
	}
	call.Cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("Cleanup left %s", dir)
	}

	for name, c := range map[string]struct {
		files []domain.SandboxedRunFile
		ids   []string
	}{
		"forbidden ledger id": {ids: []string{"led_secret"}},
		"missing ledger id":   {ids: []string{"led_gone"}},
		"not a ledger id":     {ids: []string{"/etc/passwd"}},
		"over the byte cap":   {files: []domain.SandboxedRunFile{{Name: "big", Data: make([]byte, 65)}}},
		"too many inputs":     {files: []domain.SandboxedRunFile{{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "d"}}},
		"path as a name":      {files: []domain.SandboxedRunFile{{Name: "../x"}}},
		"empty name":          {files: []domain.SandboxedRunFile{{Name: ""}}},
		"duplicate name":      {files: []domain.SandboxedRunFile{{Name: "a"}, {Name: "a"}}},
	} {
		if _, err := st.StageSnapshot(ctx, c.files, c.ids); err == nil {
			t.Errorf("%s: must be refused", name)
		}
	}
	left, _ := filepath.Glob(filepath.Join(root, "run-*"))
	if len(left) != 0 {
		t.Fatalf("a refused snapshot left %v", left)
	}
}
