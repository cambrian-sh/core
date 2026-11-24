package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/cambrian-sh/core/domain"
	"github.com/cambrian-sh/core/internal/config"
	"github.com/cambrian-sh/core/internal/kernel"
	skilldiscovery "github.com/cambrian-sh/core/internal/skill/discovery"
	"github.com/cambrian-sh/core/internal/storage"
)

// ADR-0075 Amendment A1: the plugin seams for profile and skill folders.
func TestRegistry_AddAgentProfileDirAndSkillDir(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, add := range map[string]func(*Registry, string) error{
		"profiles": (*Registry).AddAgentProfileDir,
		"skills":   (*Registry).AddSkillDir,
	} {
		r := &Registry{}
		for _, bad := range []string{"", "  ", "relative/dir", file, filepath.Join(dir, "missing")} {
			if err := add(r, bad); err == nil {
				t.Errorf("%s: %q was accepted", name, bad)
			}
		}
		if err := add(r, dir); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := add(r, dir+string(filepath.Separator)); err != nil {
			t.Fatalf("%s: repeat: %v", name, err)
		}
	}
	r := &Registry{}
	for i := 0; i < 2; i++ {
		if err := r.AddAgentProfileDir(dir); err != nil {
			t.Fatal(err)
		}
		if err := r.AddSkillDir(dir); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.profileDirs) != 1 || len(r.skillDirs) != 1 {
		t.Fatalf("a repeated folder must be a no-op: profiles %v skills %v", r.profileDirs, r.skillDirs)
	}
}

// folderPlugin ships a profile folder and a skill folder, and publishes the
// tools its profile uses plus one it does not.
type folderPlugin struct{ profiles, skills string }

func (p folderPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: "folder-test", DisplayName: "folder-test", Version: "test"}
}

func (p folderPlugin) Register(r *Registry) error {
	if err := r.AddAgentProfileDir(p.profiles); err != nil {
		return err
	}
	if err := r.AddSkillDir(p.skills); err != nil {
		return err
	}
	read := publishedFn(func(context.Context, json.RawMessage) (domain.PublishedToolResult, error) {
		return domain.PublishedToolResult{Text: "ok"}, nil
	})
	for _, name := range []string{"read_one", "read_two", "write_three"} {
		eff := domain.EffectRead
		if name == "write_three" {
			eff = domain.EffectWrite
		}
		if err := r.PublishTool("folder-test", domain.PublishedTool{Name: name, Description: name,
			InputSchema: []byte(`{"type":"object"}`), Effects: []domain.ToolEffect{eff}, AgentCallable: true}, read); err != nil {
			return err
		}
	}
	return nil
}

const folderProfile = `name: inspector
description: Inspects records with the two read tools.
role: "You inspect records."
capabilities:
  - analysis
skills:
  - inspect
tools:
  - read_one
  - read_two
trust_tier: first-party
`

const folderSkill = `---
name: inspect
description: Inspect a record.
tools:
  - read_one
  - read_two
---

Read the record, then report.
`

func writePluginFolders(t *testing.T) (profiles, skills string) {
	t.Helper()
	root := t.TempDir()
	profiles, skills = filepath.Join(root, "profiles"), filepath.Join(root, "skills")
	for _, d := range []string{profiles, filepath.Join(skills, "inspect")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(profiles, "inspector.yaml"), []byte(folderProfile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skills, "inspect", "SKILL.md"), []byte(folderSkill), 0o644); err != nil {
		t.Fatal(err)
	}
	return profiles, skills
}

// bootAgents runs the composition root's agent registration (registerAgents)
// over a fresh store for a plugin set, as the kernel boot does.
func bootAgents(t *testing.T, agentsDir string, plugins []Plugin) (*kernelBuild, *storage.BBoltAdapter) {
	t.Helper()
	return bootAgentsWith(t, agentsDir, plugins, nil)
}

// bootAgentsWith is bootAgents with a change to the kernel config first (nil:
// none), e.g. the composed-worker runtime switched on.
func bootAgentsWith(t *testing.T, agentsDir string, plugins []Plugin, mut func(*config.Config)) (*kernelBuild, *storage.BBoltAdapter) {
	t.Helper()
	composed, err := applyPlugins(Options{Plugins: plugins})
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewBBoltAdapterNoScan(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	cfg := &config.Config{}
	cfg.Metabolism.AgentsDir = agentsDir
	if mut != nil {
		mut(cfg)
	}
	addPluginAgentReadPaths(cfg, composed)
	b := &kernelBuild{ctx: context.Background(), cfg: cfg, composed: composed, reg: kernel.NewAgentRepoDecorator(store)}
	b.registerAgents()
	return b, store
}

// ADR-0075 Amendment A end to end (ENG-2832): through applyPlugins and the
// composition root's registration, a plugin's profile becomes an agent that
// runs on the kernel's runtime by its absolute path, is told the whole skill
// set, has exactly its allowlist as grants (not the plugin's other tool), and
// its skill is served; confined agents may read both folders. Without the
// plugin, neither the agent nor the skill exists.
func TestE2E_PluginShipsAProfileAndItsSkill(t *testing.T) {
	ctx := context.Background()
	agentsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(agentsDir, storage.ProfileRuntimeFile), []byte("# runtime\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	profiles, skills := writePluginFolders(t)
	plugin := folderPlugin{profiles: profiles, skills: skills}

	b, store := bootAgents(t, agentsDir, []Plugin{plugin})
	rec, err := store.GetAgentRecord("inspector")
	if err != nil {
		t.Fatalf("the plugin's profile was not registered: %v", err)
	}
	wantArgs := []string{"--profile", filepath.Join(profiles, "inspector.yaml"), "--agent-id", "inspector",
		"--skills-dir", absOr("skills"), "--skills-dir", skills}
	if !slices.Equal(rec.LaunchArgs, wantArgs) {
		t.Fatalf("launch args = %v, want %v", rec.LaunchArgs, wantArgs)
	}
	if rec.ExecPath != storage.ProfileRuntimeFile || rec.Dir != filepath.ToSlash(agentsDir) || rec.System {
		t.Fatalf("the plugin profile must run on the kernel's runtime as a regular agent: %+v", rec)
	}
	var inspector *profileAgent
	for i := range b.profiles {
		if b.profiles[i].ID == "inspector" {
			inspector = &b.profiles[i]
		}
	}
	if inspector == nil || !slices.Equal([]string(inspector.Allow), []string{"read_one", "read_two"}) {
		t.Fatalf("profile agents = %+v, want inspector allowing exactly read_one and read_two", b.profiles)
	}

	// Grants: the allowlist expanded over the tools the plugin published.
	toolReg := domain.NewInMemoryToolRegistry()
	if _, _, err := registerPublishedAgentTools(toolReg, domain.AllowAllAuthorizer{}, b.composed.publishedTools); err != nil {
		t.Fatal(err)
	}
	grants := domain.NewInMemoryGrantsStore()
	newProfileGrantSync(grants, toolReg.All, nil, b.profiles, true).Sync(ctx, true)
	got, _ := grants.GrantsFor(ctx, "inspector")
	names := make([]string, 0, len(got))
	for _, g := range got {
		names = append(names, g.Tool)
	}
	sort.Strings(names)
	if !slices.Equal(names, []string{"read_one", "read_two"}) {
		t.Fatalf("inspector grants = %v, want exactly the two read tools", names)
	}

	// Skills: the same folder list the skill registry is built from.
	served := domain.NewInMemorySkillRegistry()
	if _, err := skilldiscovery.LoadRegistryDirs(kernelSkillDirs(b.composed.skillDirs), served); err != nil {
		t.Fatal(err)
	}
	if sk, ok := served.Get("inspect"); !ok || sk.Instructions == "" {
		t.Fatalf("the plugin's skill is not served: %+v %v", sk, ok)
	}
	sb := b.cfg.Execution.Agents.Sandbox.RuntimeReadPaths
	if !slices.Contains(sb, profiles) || !slices.Contains(sb, skills) {
		t.Fatalf("confined agents cannot read the plugin folders: %v", sb)
	}

	// Plain core: no plugin, no agent, no skill.
	bare, bareStore := bootAgents(t, agentsDir, nil)
	if _, err := bareStore.GetAgentRecord("inspector"); err == nil {
		t.Fatal("plain core registered the plugin's profile")
	}
	for _, p := range bare.profiles {
		if p.ID == "inspector" {
			t.Fatal("plain core lists the plugin's profile agent")
		}
	}
	plain := domain.NewInMemorySkillRegistry()
	if _, err := skilldiscovery.LoadRegistryDirs(kernelSkillDirs(bare.composed.skillDirs), plain); err != nil {
		t.Fatal(err)
	}
	if _, ok := plain.Get("inspect"); ok {
		t.Fatal("plain core serves the plugin's skill")
	}
}
