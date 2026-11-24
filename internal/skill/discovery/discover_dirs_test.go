package discovery

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

func writeSkill(t *testing.T, root, dir, name, tool string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: " + name + "\ndescription: d\ntools:\n  - " + tool + "\n---\n\nBody of " + dir + ".\n"
	if err := os.WriteFile(filepath.Join(root, dir, "SKILL.md"), []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}
}

// ADR-0075 Amendment A3 (ENG-2832): the kernel's skill set is its own folder
// then each plugin's, in order; a name an earlier folder serves is skipped with
// an ERROR naming both files, and a missing folder serves nothing.
func TestDiscoverDirs_OrderAndFirstNameWins(t *testing.T) {
	core, plugin := t.TempDir(), t.TempDir()
	writeSkill(t, core, "shared", "shared", "core_tool")
	writeSkill(t, core, "own", "own", "own_tool")
	writeSkill(t, plugin, "shared", "shared", "plugin_tool")
	writeSkill(t, plugin, "extra", "extra", "extra_tool")

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	reg := domain.NewInMemorySkillRegistry()
	got, err := LoadRegistryDirs([]string{core, plugin, filepath.Join(t.TempDir(), "missing")}, reg)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]domain.Skill{}
	for _, s := range got {
		byName[s.Name] = s
	}
	if len(got) != 3 || byName["extra"].Name == "" || byName["own"].Name == "" {
		t.Fatalf("skills = %+v, want own, shared, extra", got)
	}
	if g := byName["shared"].ToolGrants; len(g) != 1 || g[0] != "core_tool" {
		t.Fatalf("the core folder's skill must win a name clash; got grants %v", g)
	}
	if _, ok := reg.Get("extra"); !ok {
		t.Fatal("the plugin folder's skill is not served by the registry")
	}
	if !strings.Contains(logs.String(), "already served") || !strings.Contains(logs.String(), filepath.Join(plugin, "shared", "SKILL.md")) {
		t.Fatalf("a clash must be an ERROR naming the skipped file; got:\n%s", logs.String())
	}
}
